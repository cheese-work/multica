package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Exception-bound workflows:write push tokens (CHE-13226).
//
// GitHub refuses a push that changes .github/workflows/** unless the token
// carries workflows:write. The ordinary push set never does. The server mints
// that one extra permission only when the request names a live, owner-approved
// protected-path exception (CHE-13084) of this task's issue, repository and
// branch whose pinned paths name the workflows directory. The token holds
// contents:write and workflows:write on the one repository, nothing else, and
// the broker revokes it when the push ends.

const workflowsDirSegments = ".github/workflows"

// daemonWorkflowsPermissions reports whether permissions is exactly the
// exception-bound set. daemonGitHubTokenPermissionsAllowed stays false for it:
// no plain push or read request can carry workflows.
func daemonWorkflowsPermissions(permissions map[string]string) bool {
	return len(permissions) == 2 && permissions["contents"] == "write" && permissions["workflows"] == "write"
}

// requestsWorkflows reports whether a request asks for the workflows
// permission at any level.
func requestsWorkflows(permissions map[string]string) bool {
	_, ok := permissions["workflows"]
	return ok
}

// exceptionNamesWorkflows reports whether a pinned path pattern names a file
// below .github/workflows. A broader pattern such as .github/** does not
// qualify: the owner must have approved the workflows directory by name.
func exceptionNamesWorkflows(pattern string) bool {
	rest, ok := strings.CutPrefix(pattern, workflowsDirSegments+"/")
	return ok && rest != "" && !strings.HasPrefix(rest, "/")
}

// workflowsPushTTL is how long an authorized push waits for its token request
// before another push may replace it. The SQL uses the same five minutes.
const workflowsPushTTL = 5 * time.Minute

// maxWorkflowTokenPathLen bounds one workflow path in a token request.
const maxWorkflowTokenPathLen = 512

// workflowsTokenGrantRefusal says why a grant cannot back a workflows token for
// this push, or returns "" when it can. The grant is already known live (the
// query filters revoked and expired rows); the time check is repeated so the
// rule holds when the caller's clock and the database's differ.
func workflowsTokenGrantRefusal(g db.RunCapabilityGrant, repoID int64, branch, headSHA string, paths []string, now time.Time) string {
	switch {
	case g.RevokedAt.Valid || !g.ExpiresAt.Time.After(now):
		return "the protected-path exception is expired or revoked; ask the owner for a new one"
	case g.WorkflowsTokenMintedAt.Valid:
		return "the protected-path exception already backed a workflows token; it allows one"
	case g.WorkflowsTokenClaimedAt.Valid && g.WorkflowsTokenClaimedAt.Time.After(now.Add(-workflowsPushTTL)):
		return "another push holds the protected-path exception; retry once it ends"
	case g.PinnedRepoID.String != strconv.FormatInt(repoID, 10):
		return "the protected-path exception covers another repository"
	case !validExceptionBranch(branch) || g.PinnedBranch.String != branch:
		return "the protected-path exception covers another branch"
	case !g.PinnedHeadSha.Valid || !strings.EqualFold(g.PinnedHeadSha.String, headSHA):
		return "the protected-path exception covers another commit"
	case len(paths) == 0 || len(paths) > broker.MaxWorkflowPaths:
		return "a workflows token request must name the workflow files the push changes"
	}
	for _, p := range paths {
		if !workflowPathCovered(g.PinnedPaths, p) {
			return "the protected-path exception does not cover " + p + " by a .github/workflows pattern"
		}
	}
	return ""
}

// workflowPathCovered reports whether a changed workflow file is covered by a
// pinned pattern that names .github/workflows explicitly.
func workflowPathCovered(patterns []string, p string) bool {
	if p == "" || len(p) > maxWorkflowTokenPathLen || !broker.ChangesWorkflows(p) || strings.HasPrefix(p, "/") ||
		strings.ContainsAny(p, "\x00\\") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	for _, pat := range patterns {
		if exceptionNamesWorkflows(pat) && broker.MatchExceptionPath(pat, p) {
			return true
		}
	}
	return false
}

// workflowsPushRequest is the broker's account of one push that changes
// workflow files: the exception it relies on and what the push is.
type workflowsPushRequest struct {
	ExceptionID  string   `json:"exception_id"`
	RepositoryID int64    `json:"repo_id"`
	Branch       string   `json:"branch"`
	HeadSHA      string   `json:"head_sha"`
	Paths        []string `json:"paths"`
}

// workflowsPushDigest names one push: the task that runs it, the repository,
// the branch, the commit and the workflow files. The token request must repeat
// the same five values to consume the authorization.
func workflowsPushDigest(taskID string, repoID int64, branch, headSHA string, paths []string) string {
	sorted := append([]string{}, paths...)
	slices.Sort(sorted)
	raw, _ := json.Marshal(struct {
		Task   string   `json:"task"`
		Repo   int64    `json:"repo"`
		Branch string   `json:"branch"`
		SHA    string   `json:"sha"`
		Paths  []string `json:"paths"`
	}{taskID, repoID, branch, strings.ToLower(headSHA), sorted})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// AuthorizeDaemonWorkflowsPush is the first step of a workflows:write token:
// the broker, with every protected-path check passed and its push authorized,
// says which push it is about to make. The server checks the exception against
// that push, records the authorization and audits the attempt. No token exists
// yet; the token request that follows must match this record.
func (h *Handler) AuthorizeDaemonWorkflowsPush(w http.ResponseWriter, r *http.Request) {
	if middleware.DaemonAuthPathFromContext(r.Context()) != middleware.DaemonAuthPathDaemonToken {
		writeError(w, http.StatusForbidden, "daemon token authentication is required; retry with the runtime daemon credential")
		return
	}
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	refuse := func(msg string) { writeError(w, http.StatusForbidden, msg) }
	if task.Status != "running" || !task.IssueID.Valid {
		refuse("a workflows push is authorized only for a running task on an issue")
		return
	}
	var req workflowsPushRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 128<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body; send exception_id, repo_id, branch, head_sha and paths")
		return
	}
	workspace, err := h.Queries.GetWorkspace(r.Context(), parseUUID(workspaceID))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the workspace")
		return
	}
	exceptionID, err := parseUUIDStrict(req.ExceptionID)
	if err != nil {
		refuse("a workflows push must name the protected-path exception (exception_id)")
		return
	}
	scope := exceptionScopePrefix + defaultExceptionPolicy
	grant, err := h.Queries.GetLiveProtectedPathExceptionForIssue(r.Context(), db.GetLiveProtectedPathExceptionForIssueParams{
		ID: exceptionID, WorkspaceID: workspace.ID, IssueID: task.IssueID, Scope: scope,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		refuse("no live protected-path exception of this issue matches; workflows:write is minted only for an owner-approved exception")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the protected-path exception")
		return
	}
	if msg := workflowsTokenGrantRefusal(grant, req.RepositoryID, req.Branch, req.HeadSHA, req.Paths, time.Now()); msg != "" {
		refuse(msg)
		return
	}
	claimed, err := h.Queries.ClaimProtectedPathWorkflowsToken(r.Context(), db.ClaimProtectedPathWorkflowsTokenParams{
		ID: exceptionID, WorkspaceID: workspace.ID, IssueID: task.IssueID, Scope: scope,
		PushSha256: workflowsPushDigest(uuidToString(task.ID), req.RepositoryID, req.Branch, req.HeadSHA, req.Paths),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		refuse("the protected-path exception is no longer live, or another push holds it, or it already backed a workflows token")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record the authorized push")
		return
	}
	if err := h.writeWorkflowsTokenAudit(r, task, workspace, claimed, req.RepositoryID, req.HeadSHA, req.Paths, "issue.protected_path_exception.workflows_token_authorized"); err != nil {
		h.releaseWorkflowsClaim(r.Context(), claimed)
		writeAuditFailure(w, r, err, "issue.protected_path_exception.workflows_token_authorized")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authorized": true, "valid_for_seconds": int(workflowsPushTTL.Seconds())})
}

// consumeWorkflowsToken is the second step: a token request is honored only
// when it repeats a push the server authorized, and only once. It writes the
// refusal itself. The caller releases the record when no token results.
func (h *Handler) consumeWorkflowsToken(w http.ResponseWriter, r *http.Request, task db.AgentTaskQueue, workspace db.Workspace, req daemonGitHubTokenRequest, refuse func(string)) (db.RunCapabilityGrant, bool) {
	exceptionID, err := parseUUIDStrict(req.ExceptionID)
	if err != nil || !task.IssueID.Valid {
		refuse("a workflows token request must name the protected-path exception (exception_id) of a task on an issue")
		return db.RunCapabilityGrant{}, false
	}
	grant, err := h.Queries.ConsumeProtectedPathWorkflowsToken(r.Context(), db.ConsumeProtectedPathWorkflowsTokenParams{
		ID: exceptionID, WorkspaceID: workspace.ID, IssueID: task.IssueID, Scope: exceptionScopePrefix + defaultExceptionPolicy,
		PushSha256: workflowsPushDigest(uuidToString(task.ID), req.RepositoryID, req.Branch, req.HeadSHA, req.Paths),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		refuse("no server-authorized push matches this request, or it was already used or expired; authorize the push first")
		return db.RunCapabilityGrant{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to consume the authorized push")
		return db.RunCapabilityGrant{}, false
	}
	return grant, true
}

// writeWorkflowsTokenAudit records one step of a workflows token request:
// "authorized" before GitHub is asked, "minted" only after a token exists.
func (h *Handler) writeWorkflowsTokenAudit(r *http.Request, task db.AgentTaskQueue, workspace db.Workspace, grant db.RunCapabilityGrant, repoID int64, headSHA string, paths []string, kind string) error {
	fields := protectedPathExceptionAuditFields(grant, exceptionPolicyName(grant))
	fields["issue_id"] = uuidToString(task.IssueID)
	fields["permissions"] = "contents:write,workflows:write"
	fields["pushed_sha"] = headSHA
	fields["workflow_paths"] = strings.Join(paths, ",")
	actor := auditActor{Type: "agent", ID: task.AgentID, TaskID: task.ID, Source: "daemon"}
	return h.writeAudit(r.Context(), h.Queries, r, auditInput{
		Kind: kind, WorkspaceID: workspace.ID, TargetID: task.IssueID, After: fields, Actor: &actor,
	})
}

// releaseWorkflowsClaim gives the exception back after a request that minted no
// token, so a later push can use it. It runs even when the request is gone.
func (h *Handler) releaseWorkflowsClaim(ctx context.Context, grant db.RunCapabilityGrant) {
	err := h.Queries.ReleaseProtectedPathWorkflowsToken(context.WithoutCancel(ctx), db.ReleaseProtectedPathWorkflowsTokenParams{
		ID: grant.ID, WorkspaceID: grant.WorkspaceID,
	})
	if err != nil {
		slog.Error("release workflows token claim failed", "grant_id", uuidToString(grant.ID), "error", err)
	}
}

// daemonGitHubTokenRevoker is a minter that can also revoke a token it issued.
type daemonGitHubTokenRevoker interface {
	Revoke(ctx context.Context, installationID int64, token mint.Secret) error
}

// revokeDaemonGitHubToken revokes a token that must not reach the caller.
func (h *Handler) revokeDaemonGitHubToken(ctx context.Context, installationID int64, token mint.Secret) {
	var minter daemonGitHubTokenMinter = githubAppDaemonTokenMinter{}
	if h.githubDaemonTokenMinter != nil {
		minter = h.githubDaemonTokenMinter
	}
	revoker, ok := minter.(daemonGitHubTokenRevoker)
	if !ok {
		slog.Error("workflows token cannot be revoked: minter has no revoke", "installation_id", installationID)
		return
	}
	if err := revoker.Revoke(context.WithoutCancel(ctx), installationID, token); err != nil {
		slog.Error("workflows token revoke failed", "installation_id", installationID, "error", err)
	}
}

func (githubAppDaemonTokenMinter) Revoke(ctx context.Context, installationID int64, token mint.Secret) error {
	minter, err := mint.NewGitHubMinter(mint.GitHubConfig{
		BaseURL: githubAPIBase, AppID: strings.TrimSpace(os.Getenv("GITHUB_APP_ID")),
		InstallationID: installationID, PrivateKeyPEM: []byte(strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY"))),
		HTTPClient: githubHTTPClient,
	})
	if err != nil {
		return err
	}
	return minter.Revoke(ctx, token)
}
