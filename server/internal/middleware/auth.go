package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func uuidToString(u pgtype.UUID) string { return util.UUIDToString(u) }

// rejectDeniedUser writes the response and returns true when the
// authenticated user's account has been deleted, is temporarily disabled, or
// is outside ACCESS_ALLOWED_EMAILS. email is the credential's own email claim
// when it carries one; otherwise the allowlist resolves it from userID.
func rejectDeniedUser(w http.ResponseWriter, r *http.Request, userID, email, authPath string) bool {
	if err := auth.CheckAccountNotDeleted(r.Context(), userID); err != nil {
		if errors.Is(err, auth.ErrAccountDeleted) {
			slog.Info(
				"auth: deleted account rejected",
				"path", r.URL.Path,
				"user_id", userID,
				"auth_path", authPath,
			)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(auth.AccountDeletedBody))
			return true
		}
		slog.Error("auth: account state check failed", "path", r.URL.Path, "user_id", userID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "failed to verify account access")
		return true
	}
	if auth.IsTemporarilyDisabledUser(userID, email) {
		slog.Warn(
			"auth: temporarily disabled user rejected",
			"path", r.URL.Path,
			"user_id", userID,
			"auth_path", authPath,
		)
		writeError(w, http.StatusForbidden, auth.TemporarilyDisabledUserError)
		return true
	}
	if err := auth.CheckUserAccess(r.Context(), userID, email); err != nil {
		if errors.Is(err, auth.ErrAccessNotAllowed) {
			slog.Warn(
				"auth: user outside access allowlist rejected",
				"path", r.URL.Path,
				"user_id", userID,
				"auth_path", authPath,
			)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(auth.AccessNotAllowedBody))
			return true
		}
		slog.Error("auth: access allowlist check failed", "path", r.URL.Path, "user_id", userID, "error", err)
		writeError(w, http.StatusServiceUnavailable, "failed to verify account access")
		return true
	}
	return false
}

// Auth middleware validates JWT tokens or Personal Access Tokens.
// Token sources (in priority order):
//  1. Authorization: Bearer <token> header (PAT or JWT)
//  2. multica_auth HttpOnly cookie (JWT) — requires valid CSRF token for state-changing requests
//
// Sets X-User-ID and X-User-Email headers on the request for downstream handlers.
//
// patCache is optional; when non-nil, PAT lookups are cached with a short
// TTL (auth.AuthCacheTTL). On cache hit the middleware skips both the DB
// SELECT and the last_used_at UPDATE — last_used_at is therefore refreshed
// at most once per TTL window per token, not per request.
//
// cfSigner is optional; when non-nil, a session renewed here also gets fresh
// CloudFront cookies. It is wired into THIS middleware rather than left to
// RefreshCloudFrontCookies because renewal is what makes the two clocks
// diverge: every route group that can renew must re-sign, and only the
// renewer knows it renewed. A group that mounts Auth without the CDN
// middleware (the plugin bridge) would otherwise slide the session forward
// while leaving the CDN policy pinned to the original login.
func Auth(queries *db.Queries, patCache *auth.PATCache, cfSigner *auth.CloudFrontSigner) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// X-Actor-Source is server-set only — any value supplied by
			// the client is untrusted and discarded before the auth
			// branches run. Each successful auth path re-stamps it. This
			// is what prevents a client from sending a normal mul_ PAT
			// plus a forged `X-Actor-Source: member` (or anything else)
			// to convince a downstream handler that its request came
			// from a non-task-token path.
			r.Header.Del("X-Actor-Source")
			// X-Session-ID is the signed `sid` claim of a JWT login, set
			// below; a passkey assertion binds a card answer to it.
			r.Header.Del("X-Session-ID")
			r.Header.Del(auth.SessionGenerationHeader)
			r.Header.Del("X-Task-Token-Purpose")
			r.Header.Del("X-Governance-Case-ID")
			r.Header.Del("X-Governance-Attempt-ID")
			r.Header.Del("X-Governance-Attempt-Fence")
			r.Header.Del("X-Governance-Evidence-Epoch")

			// Agent identity is server-set for exactly the same reason,
			// and the rest of the codebase already assumes it (see
			// resolveActor, actor_guards.go, CreateIssue). Only the mat_
			// branch below re-stamps these from the token row.
			//
			// Without the strip, resolveActor's pair requirement was not a
			// boundary: BOTH ids are readable by any workspace member
			// (GET /api/issues/{id}/task-runs returns agent_id + task_id),
			// so a member could replay a live pair on their own JWT/PAT and
			// be resolved as that agent — and, since MUL-6951, act with the
			// authority of that run's originator. MUL-3428, reported and
			// fixed in #4313.
			r.Header.Del("X-Agent-ID")
			r.Header.Del("X-Task-ID")

			tokenString, fromCookie := extractToken(r)
			if tokenString == "" {
				slog.Debug("auth: no token found", "path", r.URL.Path)
				writeAuthenticationError(w, r, `{"error":"missing authorization"}`)
				return
			}

			// Cookie-based auth requires CSRF validation for state-changing methods.
			if fromCookie && !auth.ValidateCSRF(r) {
				slog.Debug("auth: CSRF validation failed", "path", r.URL.Path)
				http.Error(w, `{"error":"CSRF validation failed"}`, http.StatusForbidden)
				return
			}

			// Agent task token: "mat_" prefix. Minted by the server at
			// task-claim time and injected by the daemon into the agent
			// process. Authoritative for actor identity — the bound
			// (user_id, agent_id, task_id, workspace_id) triple is
			// written into request headers here, OVERRIDING whatever the
			// client sent, so a downstream actor-resolver cannot be
			// tricked by a client that strips or forges X-Agent-ID /
			// X-Task-ID. Human-only endpoints (e.g. agent env
			// management) reject requests authenticated this way; see
			// `actorSourceFromRequest`. MUL-2600.
			if strings.HasPrefix(tokenString, "mat_") {
				if queries == nil {
					writeAuthenticationError(w, r, `{"error":"invalid token"}`)
					return
				}
				hash := auth.HashToken(tokenString)
				tt, err := queries.GetTaskTokenByHash(r.Context(), hash)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						slog.Warn("auth: invalid task token", "path", r.URL.Path, "error", err)
						writeInvalidTaskToken(w, r)
						return
					}
					if r.Context().Err() == context.Canceled && errors.Is(err, context.Canceled) {
						w.WriteHeader(StatusClientClosedRequest)
						return
					}
					slog.Warn("auth: task token lookup unavailable", "path", r.URL.Path, "error", err)
					http.Error(w, `{"error":"task token lookup unavailable"}`, http.StatusServiceUnavailable)
					return
				}
				switch tt.Purpose {
				case "agent_task":
					if tt.GovernanceCaseID.Valid || tt.GovernanceAttemptID.Valid || tt.GovernanceAttemptFence.Valid || tt.GovernanceEvidenceEpoch.Valid {
						writeInvalidTaskToken(w, r)
						return
					}
				default:
					writeInvalidTaskToken(w, r)
					return
				}
				userID := uuidToString(tt.UserID)
				if rejectDeniedUser(w, r, userID, "", "task_token") {
					return
				}
				boundWorkspaceID := uuidToString(tt.WorkspaceID)
				// An explicit workspace selector that disagrees with the
				// token's binding is rejected here, BEFORE the overwrite
				// below erases what the client asked for. Silently
				// swapping the target let a request for workspace B run
				// against A (GitHub #9403).
				if checkTaskTokenWorkspaceTarget(w, r, queries, boundWorkspaceID) {
					return
				}
				r.Header.Set("X-User-ID", userID)
				r.Header.Set("X-Agent-ID", uuidToString(tt.AgentID))
				r.Header.Set("X-Task-ID", uuidToString(tt.TaskID))
				r.Header.Set("X-Workspace-ID", uuidToString(tt.WorkspaceID))
				r.Header.Set("X-Task-Token-Purpose", tt.Purpose)
				// X-Actor-Source flags the auth path so resolveActor and
				// any owner-only handler can deny without re-querying the
				// token table.
				r.Header.Set("X-Actor-Source", "task_token")
				// The mark comes from the stored task, never a header. If it
				// cannot be read the request is refused: a recovery run must
				// not pass as an ordinary one.
				recovery, err := queries.IsBudgetRecoveryTask(r.Context(), tt.TaskID)
				if err != nil {
					slog.Warn("auth: read task kind", "path", r.URL.Path, "error", err)
					writeError(w, http.StatusInternalServerError, "failed to authenticate")
					return
				}
				ctx := r.Context()
				if recovery {
					ctx = dispatch.WithBudgetRecoveryCaller(ctx)
				}
				run := NewTaskRun(tt.UserID, tt.AgentOwnerID, tt.OriginatorUserID, tt.AccountableUserID)
				next.ServeHTTP(w, r.WithContext(WithTaskRun(ctx, run)))
				return
			}

			// PAT: tokens starting with "mul_"
			if strings.HasPrefix(tokenString, "mul_") {
				hash := auth.HashToken(tokenString)

				// Cache hit: TTL has not expired, the token was valid the
				// last time we looked, and nothing has invalidated the
				// entry since. Skip the DB SELECT and the last_used_at
				// UPDATE — last_used_at is bumped once per TTL window.
				if userID, ok := patCache.Get(r.Context(), hash); ok {
					if rejectDeniedUser(w, r, userID, "", "pat_cache") {
						return
					}
					r.Header.Set("X-User-ID", userID)
					r.Header.Set("X-Actor-Source", "pat")
					next.ServeHTTP(w, r.WithContext(withPersonalAccessToken(r.Context())))
					return
				}

				if queries == nil {
					writeAuthenticationError(w, r, `{"error":"invalid token"}`)
					return
				}
				fence := patCache.Begin() // before the read: a revoke in between must win
				pat, err := queries.GetPersonalAccessTokenByHash(r.Context(), hash)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						slog.Warn("auth: invalid PAT", "path", r.URL.Path, "error", err)
						writeAuthenticationError(w, r, `{"error":"invalid token"}`)
						return
					}
					slog.Warn("auth: PAT lookup unavailable", "path", r.URL.Path, "error", err)
					http.Error(w, `{"error":"pat lookup unavailable"}`, http.StatusServiceUnavailable)
					return
				}

				// A scoped PAT is a restricted credential: it reaches only the
				// routes its scope names and is never cached, so a cache hit
				// can never widen it to the owner's full access.
				if len(pat.Scopes) > 0 && !scopedPATMayCall(r, pat.Scopes) {
					writeError(w, http.StatusForbidden, "this token is restricted to its scope")
					return
				}

				userID := uuidToString(pat.UserID)
				if rejectDeniedUser(w, r, userID, "", "pat") {
					return
				}
				r.Header.Set("X-User-ID", userID)
				r.Header.Set("X-Actor-Source", "pat")

				// Clamp cache TTL to the token's remaining lifetime so a
				// PAT expiring in <AuthCacheTTL can't continue passing
				// auth on a cache hit after expires_at.
				var expiresAt time.Time
				if pat.ExpiresAt.Valid {
					expiresAt = pat.ExpiresAt.Time
				}
				if len(pat.Scopes) == 0 {
					patCache.SetIfNotInvalidated(r.Context(), fence, hash, userID, auth.TTLForExpiry(time.Now(), expiresAt))
				}

				// Cache miss = TTL expired (or first use after revoke /
				// process restart). Refresh last_used_at; subsequent hits
				// within the TTL window skip this write entirely.
				go queries.UpdatePersonalAccessTokenLastUsed(context.Background(), pat.ID)

				next.ServeHTTP(w, r.WithContext(withPersonalAccessToken(r.Context())))
				return
			}

			// JWT
			token, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
				if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
					return nil, jwt.ErrSignatureInvalid
				}
				return auth.JWTSecret(), nil
			})
			if err != nil || !token.Valid {
				slog.Warn("auth: invalid token", "path", r.URL.Path, "error", err)
				writeAuthenticationError(w, r, `{"error":"invalid token"}`)
				return
			}

			claims, ok := token.Claims.(jwt.MapClaims)
			if !ok {
				slog.Warn("auth: invalid claims", "path", r.URL.Path)
				writeAuthenticationError(w, r, `{"error":"invalid claims"}`)
				return
			}

			sub, ok := claims["sub"].(string)
			if !ok || strings.TrimSpace(sub) == "" {
				slog.Warn("auth: invalid claims", "path", r.URL.Path)
				writeAuthenticationError(w, r, `{"error":"invalid claims"}`)
				return
			}
			email, _ := claims["email"].(string)
			if rejectDeniedUser(w, r, sub, email, "jwt") {
				return
			}
			r.Header.Set("X-User-ID", sub)
			// The generation this JWT was signed with, for handlers that
			// must recheck it inside their own transaction.
			r.Header.Set(auth.SessionGenerationHeader, strconv.Itoa(int(auth.SessionGeneration(claims))))
			r.Header.Set("X-Actor-Source", "cli_jwt")
			if method, ok := claims["amr"].(string); ok && method == "interactive" {
				r.Header.Set("X-Actor-Source", "interactive_jwt")
			}
			if sid, ok := claims["sid"].(string); ok {
				r.Header.Set("X-Session-ID", sid)
			}
			if email != "" {
				r.Header.Set("X-User-Email", email)
			}

			// Revocation: a bumped user.session_generation kills every JWT
			// minted before it. Nil queries exists only in JWT-only unit tests;
			// production always wires a database.
			if queries != nil && !checkSessionGeneration(w, r, claims, queries, !requiresFreshGeneration(r.URL.Path)) {
				return
			}

			// Sliding session: a browser that keeps using the app keeps its
			// cookie, instead of being logged out on the anniversary of its
			// login. No-op until the session drops below half its TTL
			// (MUL-7436).
			r, ok = renewCookieSession(w, r, claims, fromCookie, cfSigner, queries)
			if !ok {
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// extractToken returns the bearer token and whether it came from a cookie.
// Priority: Authorization header > multica_auth cookie.
func extractToken(r *http.Request) (token string, fromCookie bool) {
	if authHeader := r.Header.Get("Authorization"); authHeader != "" {
		tokenString := strings.TrimPrefix(authHeader, "Bearer ")
		if tokenString != authHeader {
			return tokenString, false
		}
	}

	if cookie, err := r.Cookie(auth.AuthCookieName); err == nil && cookie.Value != "" {
		return cookie.Value, true
	}

	return "", false
}

// issuesReadIssueID matches the {id} of an issue route: a canonical UUID or a
// workspace identifier such as CHE-9726. It is deliberately strict so the static
// siblings chi routes before {id} (search, child-progress, review-findings,
// unread, ...) are never taken for an id.
var issuesReadIssueID = regexp.MustCompile(`^(?:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[A-Za-z][A-Za-z0-9]*-[0-9]+)$`)

// issuesReadMayCall reports whether method and path are one of the five GET
// routes the issues:read scope opens: the issue list, one issue, its comments,
// its task runs, and the property definitions. HEAD and every other method fail.
func issuesReadMayCall(method, path string) bool {
	if method != http.MethodGet {
		return false
	}
	segments := strings.Split(path, "/")
	// "" "api" ...: a leading slash yields an empty first segment.
	if len(segments) < 3 || segments[0] != "" || segments[1] != "api" {
		return false
	}
	switch segments[2] {
	case "properties":
		return len(segments) == 3
	case "issues":
		switch len(segments) {
		case 3:
			return true
		case 4:
			return issuesReadIssueID.MatchString(segments[3])
		case 5:
			return issuesReadIssueID.MatchString(segments[3]) && (segments[4] == "comments" || segments[4] == "task-runs")
		}
	}
	return false
}

// scopedPATMayCall reports whether a scoped PAT may call this route. Each scope
// opens only its own routes: decisions:feed the answer feed and its ack,
// decisions:ci_request the CI decision-card create, decisions:read the state
// read of one decision, issues:read the five issue GET routes. Nothing else.
func scopedPATMayCall(r *http.Request, scopes []string) bool {
	path := r.URL.Path
	if slices.Contains(scopes, "issues:read") && issuesReadMayCall(r.Method, path) {
		return true
	}
	switch r.Method {
	case http.MethodGet:
		if rest, found := strings.CutPrefix(path, "/api/decisions/"); found {
			if id, state := strings.CutSuffix(rest, "/state"); state && id != "" && !strings.Contains(id, "/") && id != "feed" {
				return slices.Contains(scopes, "decisions:read")
			}
		}
		return path == "/api/decisions/feed" && slices.Contains(scopes, "decisions:feed")
	case http.MethodPost:
		if path == "/api/decisions/ci" {
			return slices.Contains(scopes, "decisions:ci_request")
		}
		rest, found := strings.CutPrefix(path, "/api/decisions/feed/")
		id, ack := strings.CutSuffix(rest, "/ack")
		return found && ack && id != "" && !strings.Contains(id, "/") && slices.Contains(scopes, "decisions:feed")
	}
	return false
}
