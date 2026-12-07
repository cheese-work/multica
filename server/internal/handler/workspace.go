package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/askguard"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/integrations/ghstack"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/mergequeue"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/queueorder"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

var nonAlpha = regexp.MustCompile(`[^a-zA-Z]`)
var nonAlphanumeric = regexp.MustCompile(`[^a-zA-Z0-9]`)
var workspaceSlugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
var issuePrefixPattern = regexp.MustCompile(`^[A-Z0-9]{1,10}$`)

// defaultIssuePrefixFromSlug derives a new workspace's default issue prefix
// from its slug: alphanumerics only, first 4 chars, uppercased.
// Examples: "acme" → "ACME", "front-end" → "FRON", "team-2" → "TEAM".
//
// The slug — not the name — is the derivation source on purpose (MUL-6050).
// Name is the one field in the create flow that accepts non-ASCII, so deriving
// an ASCII-only prefix from it forced every CJK/emoji-named workspace onto the
// same "WS" fallback. Slug is validated as `^[a-z0-9]+(-[a-z0-9]+)*$` and
// required, so it always yields a non-empty, workspace-specific prefix.
//
// Kept byte-for-byte in sync with the client-side preview in
// packages/views/onboarding/steps/step-workspace.tsx — what the user sees on
// the create screen has to be what the server would derive.
func defaultIssuePrefixFromSlug(slug string) string {
	head := nonAlphanumeric.ReplaceAllString(slug, "")
	if head == "" {
		// Unreachable for a validated slug; keeps the function total so a
		// future caller can never persist an empty prefix.
		return "WS"
	}
	if len(head) > 4 {
		head = head[:4]
	}
	return strings.ToUpper(head)
}

// legacyIssuePrefixFromName is the pre-MUL-6050 derivation: first 3 ASCII
// letters of the workspace name, uppercased, "WS" when the name has none.
//
// FROZEN — do not "fix" this to match defaultIssuePrefixFromSlug. Its only
// caller is getIssuePrefix's fallback for workspaces whose stored prefix is
// empty (rows predating the column). Issue identifiers are computed at read
// time from the current prefix, so changing what this returns would silently
// rewrite the identifier of every historical issue in those workspaces.
// Deliberate product decision: no backfill, existing workspaces stay as they
// are; only newly created ones follow the slug-derived rule.
func legacyIssuePrefixFromName(name string) string {
	letters := nonAlpha.ReplaceAllString(name, "")
	if len(letters) == 0 {
		return "WS"
	}
	letters = strings.ToUpper(letters)
	if len(letters) > 3 {
		letters = letters[:3]
	}
	return letters
}

// normalizeIssuePrefix trims and uppercases a client-supplied issue prefix.
// An all-whitespace value means "not provided" and reports ("", true) so the
// caller can fall back to its default. Anything else must be 1-10 chars of
// A-Z0-9, mirroring the client-side guardrail in
// packages/views/settings/components/workspace-tab.tsx.
func normalizeIssuePrefix(raw string) (string, bool) {
	prefix := strings.ToUpper(strings.TrimSpace(raw))
	if prefix == "" {
		return "", true
	}
	if !issuePrefixPattern.MatchString(prefix) {
		return "", false
	}
	return prefix, true
}

const issuePrefixFormatError = "issue prefix must be 1-10 uppercase letters or digits"

type WorkspaceResponse struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	Description *string `json:"description"`
	Context     *string `json:"context"`
	Settings    any     `json:"settings"`
	Repos       any     `json:"repos"`
	IssuePrefix string  `json:"issue_prefix"`
	AvatarURL   *string `json:"avatar_url"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	// SchedulingPausedAt / SchedulingPausedBy are set while an owner or admin
	// holds claims for every agent in the workspace. Both null when scheduling runs.
	SchedulingPausedAt *string `json:"scheduling_paused_at"`
	SchedulingPausedBy *string `json:"scheduling_paused_by"`
	PinnedAt           *string `json:"pinned_at,omitempty"`
}

func (h *Handler) workspaceToResponse(w db.Workspace) WorkspaceResponse {
	var settings any
	if w.Settings != nil {
		json.Unmarshal(w.Settings, &settings)
	}
	if settings == nil {
		settings = map[string]any{}
	}
	var repos any
	if w.Repos != nil {
		json.Unmarshal(w.Repos, &repos)
	}
	if repos == nil {
		repos = []any{}
	}
	return WorkspaceResponse{
		ID:          uuidToString(w.ID),
		Name:        w.Name,
		Slug:        w.Slug,
		Description: textToPtr(w.Description),
		Context:     textToPtr(w.Context),
		Settings:    settings,
		Repos:       repos,
		IssuePrefix: w.IssuePrefix,
		AvatarURL:   h.resolveAvatarURLPtr(textToPtr(w.AvatarUrl)),
		CreatedAt:   timestampToString(w.CreatedAt),
		UpdatedAt:   timestampToString(w.UpdatedAt),

		SchedulingPausedAt: timestampToPtr(w.SchedulingPausedAt),
		SchedulingPausedBy: uuidToPtr(w.SchedulingPausedBy),
	}
}

// guestWorkspaceSettings are the settings a guest's issue page reads to decide
// what to show; everything else in settings configures the workspace.
var guestWorkspaceSettings = []string{
	"github_enabled",
	"github_pr_sidebar_enabled",
	"github_auto_link_prs_enabled",
}

// workspaceResponseFor is workspaceToResponse narrowed to the viewer's role.
// A guest (MUL-9420) gets what identifies and displays the workspace, not the
// agent instructions (context), repositories, or settings that configure it.
// The fields stay present, empty, so every client parses the same shape.
func (h *Handler) workspaceResponseFor(w db.Workspace, role string) WorkspaceResponse {
	resp := h.workspaceToResponse(w)
	if !projectaccess.IsGuestRole(role) {
		return resp
	}
	settings := map[string]any{}
	if all, ok := resp.Settings.(map[string]any); ok {
		for _, key := range guestWorkspaceSettings {
			if v, ok := all[key]; ok {
				settings[key] = v
			}
		}
	}
	resp.Context = nil
	resp.Settings = settings
	resp.Repos = []any{}
	return resp
}

type MemberResponse struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	UserID      string `json:"user_id"`
	Role        string `json:"role"`
	CreatedAt   string `json:"created_at"`
}

func memberToResponse(m db.Member) MemberResponse {
	return MemberResponse{
		ID:          uuidToString(m.ID),
		WorkspaceID: uuidToString(m.WorkspaceID),
		UserID:      uuidToString(m.UserID),
		Role:        m.Role,
		CreatedAt:   timestampToString(m.CreatedAt),
	}
}

func (h *Handler) ListWorkspaces(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	workspaces, err := h.Queries.ListWorkspaces(r.Context(), parseUUID(userID))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list workspaces")
		return
	}

	// A task token is bound to one workspace, and Auth stamps that workspace
	// into X-Workspace-ID. List only that one, so an agent the owner started
	// in one workspace never sees the owner's other workspaces.
	boundWorkspaceID := ""
	if r.Header.Get("X-Actor-Source") == "task_token" {
		boundWorkspaceID = r.Header.Get("X-Workspace-ID")
	}

	resp := make([]WorkspaceResponse, 0, len(workspaces))
	for _, ws := range workspaces {
		if boundWorkspaceID != "" && uuidToString(ws.ID) != boundWorkspaceID {
			continue
		}
		item := h.workspaceResponseFor(db.Workspace{
			ID: ws.ID, Name: ws.Name, Slug: ws.Slug, Description: ws.Description,
			Settings: ws.Settings, CreatedAt: ws.CreatedAt, UpdatedAt: ws.UpdatedAt,
			Context: ws.Context, Repos: ws.Repos, IssuePrefix: ws.IssuePrefix,
			IssueCounter: ws.IssueCounter, AvatarUrl: ws.AvatarUrl,
			AttributionFailClosed: ws.AttributionFailClosed,
			ExportRedactionMode:   ws.ExportRedactionMode, ExportManifestRetentionDays: ws.ExportManifestRetentionDays,
			DecisionPasskeyGate: ws.DecisionPasskeyGate, PolicyRevision: ws.PolicyRevision,
			SchedulingPausedAt: ws.SchedulingPausedAt, SchedulingPausedBy: ws.SchedulingPausedBy,
		}, ws.Role)
		if ws.PinnedAt.Valid {
			pinnedAt := timestampToString(ws.PinnedAt)
			item.PinnedAt = &pinnedAt
		}
		resp = append(resp, item)
	}

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) SetWorkspacePinned(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDOrBadRequest(w, workspaceIDFromURL(r, "id"), "workspace id")
	if !ok {
		return
	}
	member, ok := h.workspaceMember(w, r, uuidToString(id))
	if !ok {
		return
	}
	var req struct {
		Pinned *bool `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Pinned == nil {
		writeError(w, http.StatusBadRequest, "pinned must be a boolean")
		return
	}
	pinnedAt, err := h.Queries.SetWorkspacePinned(r.Context(), db.SetWorkspacePinnedParams{
		WorkspaceID: id, UserID: member.UserID, Pinned: *req.Pinned,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update workspace pin")
		return
	}
	var result *string
	if pinnedAt.Valid {
		value := timestampToString(pinnedAt)
		result = &value
	}
	writeJSON(w, http.StatusOK, map[string]any{"pinned_at": result})
}

func (h *Handler) GetWorkspace(w http.ResponseWriter, r *http.Request) {
	id := workspaceIDFromURL(r, "id")
	idUUID, ok := parseUUIDOrBadRequest(w, id, "workspace id")
	if !ok {
		return
	}

	member, ok := h.workspaceMember(w, r, id)
	if !ok {
		return
	}

	ws, err := h.Queries.GetWorkspace(r.Context(), idUUID)
	if err != nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	writeJSON(w, http.StatusOK, h.workspaceResponseFor(ws, member.Role))
}

type CreateWorkspaceRequest struct {
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	Description *string `json:"description"`
	Context     *string `json:"context"`
	IssuePrefix *string `json:"issue_prefix"`
}

func (h *Handler) CreateWorkspace(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	// Self-host gate (#3433): when the operator has set
	// DISABLE_WORKSPACE_CREATION=true, no caller — including existing
	// workspace owners — may create additional workspaces. The frontend
	// hides every "Create workspace" affordance via /api/config, but the
	// 403 here is the only authoritative check.
	if h.cfg.DisableWorkspaceCreation {
		writeError(w, http.StatusForbidden, "workspace creation is disabled for this instance")
		return
	}

	// Self-host allowlist (#9400): when WORKSPACE_CREATION_ALLOWED_EMAILS is
	// set, only those accounts may create workspaces. The UI does not hide
	// the entry points for other users; this 403 is the enforcement point.
	if len(h.cfg.WorkspaceCreationAllowedEmails) > 0 {
		user, err := h.Queries.GetUser(r.Context(), parseUUID(userID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeError(w, http.StatusUnauthorized, "user not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to load user")
			return
		}
		if !contains(h.cfg.WorkspaceCreationAllowedEmails, strings.TrimSpace(user.Email)) {
			writeError(w, http.StatusForbidden, "workspace creation is restricted to selected users on this instance")
			return
		}
	}

	var req CreateWorkspaceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	req.Slug = strings.ToLower(strings.TrimSpace(req.Slug))
	if req.Name == "" || req.Slug == "" {
		writeError(w, http.StatusBadRequest, "name and slug are required")
		return
	}
	if !workspaceSlugPattern.MatchString(req.Slug) {
		writeError(w, http.StatusBadRequest, "slug must contain only lowercase letters, numbers, and hyphens")
		return
	}
	if isReservedSlug(req.Slug) {
		writeError(w, http.StatusBadRequest, "slug is reserved")
		return
	}

	// Resolve the prefix before opening the transaction: an invalid one is a
	// 400 that should never cost a connection.
	issuePrefix := ""
	if req.IssuePrefix != nil {
		prefix, ok := normalizeIssuePrefix(*req.IssuePrefix)
		if !ok {
			writeError(w, http.StatusBadRequest, issuePrefixFormatError)
			return
		}
		issuePrefix = prefix
	}
	if issuePrefix == "" {
		issuePrefix = defaultIssuePrefixFromSlug(req.Slug)
	}

	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create workspace")
		return
	}
	defer tx.Rollback(r.Context())

	qtx := h.Queries.WithTx(tx)
	ws, err := qtx.CreateWorkspace(r.Context(), db.CreateWorkspaceParams{
		Name:        req.Name,
		Slug:        req.Slug,
		Description: ptrToText(req.Description),
		Context:     ptrToText(req.Context),
		IssuePrefix: issuePrefix,
	})
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "workspace slug already exists")
			return
		}
		slog.Warn("create workspace failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to create workspace")
		return
	}

	// Orders this membership against the passkey gate checks, as the joins do.
	if err := qtx.LockUserForMembershipChange(r.Context(), parseUUID(userID)); err != nil {
		slog.Warn("lock owner failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to add owner")
		return
	}

	_, err = qtx.CreateMember(r.Context(), db.CreateMemberParams{
		WorkspaceID: ws.ID,
		UserID:      parseUUID(userID),
		Role:        "owner",
	})
	if err != nil {
		slog.Warn("add owner failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to add owner")
		return
	}

	// Seed the 7 built-in issue statuses inside the same transaction, so a
	// workspace is never visible without its status catalog — an issue cannot
	// be created before its status can be resolved. (MUL-6243)
	if err := issuestatus.Ensure(r.Context(), qtx, ws.ID); err != nil {
		slog.Warn("seed issue statuses failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to seed issue statuses")
		return
	}

	if err := h.writeAudit(r.Context(), qtx, r, auditInput{
		Kind: "workspace.create", WorkspaceID: ws.ID, TargetID: ws.ID,
		After: workspaceCreateAuditFields(ws),
	}); err != nil {
		writeAuditFailure(w, r, err, "workspace.create")
		return
	}

	// NOTE: CreateWorkspace deliberately does NOT mark the user as
	// onboarded. The `onboarded_at` flag is owned by CompleteOnboarding
	// (Step 3 of the flow) and by AcceptInvitation (invitee joining an
	// existing workspace). This decouples "the user has a workspace"
	// from "the user has finished setup"; the workspace-layer route
	// gate (web layout / desktop App.tsx overlay) redirects un-onboarded
	// users back to /onboarding instead.

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create workspace")
		return
	}

	wsID := uuidToString(ws.ID)

	// "Is this the user's first workspace?" is derived in PostHog by looking
	// at whether they have a prior workspace_created event, not stamped at
	// emit time. Stamping here would race under concurrent creates without
	// a schema change, and the event stream answers the question exactly.
	obsmetrics.RecordEvent(h.Analytics, h.Metrics, analytics.WorkspaceCreated(userID, wsID))
	h.notifyDaemonWorkspacesChanged(userID)

	slog.Info("workspace created", append(logger.RequestAttrs(r), "workspace_id", wsID, "name", ws.Name, "slug", ws.Slug)...)
	writeJSON(w, http.StatusCreated, h.workspaceToResponse(ws))
}

type UpdateWorkspaceRequest struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	Context     *string `json:"context"`
	Settings    any     `json:"settings"`
	Repos       any     `json:"repos"`
	IssuePrefix *string `json:"issue_prefix"`
	AvatarURL   *string `json:"avatar_url"`
	// CompactPrompt sets settings.compact_prompt alone (CHE-1612); null resets
	// it to the built-in default. Raw so an explicit null is distinguishable
	// from an absent key.
	CompactPrompt json.RawMessage `json:"compact_prompt"`
	// WakeupsPaused flips the workspace wakeup pause alone (CHE-1727). The
	// server applies it to the settings it reads under the workspace lock, so a
	// client never sends, and never overwrites with, a snapshot of the blob.
	WakeupsPaused *bool `json:"wakeups_paused"`
	// AutoCompact patches settings.auto_compact alone (CHE-1806): named fields
	// overwrite, absent fields keep their saved value, null resets to the
	// defaults. Raw for the same reason as CompactPrompt.
	AutoCompact json.RawMessage `json:"auto_compact"`
	// HarnessProfile sets settings.harness_profile alone (CHE-3706); null
	// removes it so the workspace falls back to personal.
	HarnessProfile json.RawMessage `json:"harness_profile"`
	// IdleStartedGuard patches settings.idle_started_guard alone (CHE-3296):
	// named fields overwrite, absent fields keep their saved value. Owner only.
	IdleStartedGuard json.RawMessage `json:"idle_started_guard"`
	// TimeWakeupSkip sets settings.time_wakeup_skip alone (CHE-5987): the
	// object {"mode": off|warn|block}. Owner only.
	TimeWakeupSkip json.RawMessage `json:"time_wakeup_skip"`
	// AutoClose sets settings.auto_close alone (CHE-6969): the object
	// {"mode": off|warn|block}. Owner only.
	AutoClose json.RawMessage `json:"auto_close"`
	// BlockedRunSkip sets settings.blocked_run_skip alone (CHE-6973): the
	// object {"mode": off|warn|block}. Owner only.
	BlockedRunSkip json.RawMessage `json:"blocked_run_skip"`
	// RunGuard sets settings.run_guard alone (CHE-9026): the object
	// {"mode": off|warn|block}. Owner only.
	RunGuard json.RawMessage `json:"run_guard"`
	// RunBudget sets settings.run_budget alone (CHE-9026): the object
	// {"mode": off|warn|block}. Owner only.
	RunBudget json.RawMessage `json:"run_budget"`
	// WakeupLiveJoin sets settings.wakeup_live_join alone (CHE-6992): the object
	// {"mode": off|warn|block}. Owner only.
	WakeupLiveJoin json.RawMessage `json:"wakeup_live_join"`
	// AskGuardMode sets settings.ask_guard_mode alone (CHE-6123): the string
	// off|warn|block. Owner only.
	AskGuardMode json.RawMessage `json:"ask_guard_mode"`
	// DecisionAskPark sets settings.decision_ask_park alone (CHE-6460): the
	// string always|on_wait. Owner only.
	DecisionAskPark json.RawMessage `json:"decision_ask_park"`
	// The merge-queue settings (CHE-7408, plan 4.6) each set one settings key
	// alone. Owner only; mergequeue.ValidateSetting checks the values.
	MergeQueueRouting  json.RawMessage `json:"merge_queue_dequeue_routing"`
	MergeQueueBindings json.RawMessage `json:"merge_queue_actor_bindings"`
	MergeQueueWatch    json.RawMessage `json:"merge_queue_watch_issue"`
	// QueueOrder and QueueAgingMinutes each set one settings key alone
	// (CHE-8761): queue_order priority|project_rank and queue_aging_minutes
	// 5 to 720. Owner or admin; queueorder.ValidateSetting checks the values.
	QueueOrder        json.RawMessage `json:"queue_order"`
	QueueAgingMinutes json.RawMessage `json:"queue_aging_minutes"`
	// CommitAuthorApp sets settings.commit_author_app alone (CHE-10671):
	// boolean true or false. Owner or admin; defaults off.
	CommitAuthorApp json.RawMessage `json:"commit_author_app"`
	// GitHubReviewMembers and GitHubReviewAuthors each replace one settings
	// map alone (CHE-2269); validateGitHubReviewMapping checks the entries.
	GitHubReviewMembers json.RawMessage `json:"github_review_members"`
	GitHubReviewAuthors json.RawMessage `json:"github_review_authors"`

	// ExpectedBeforeDigest drives two guarded paths: CHE-764's Hermes
	// exception (hermesExceptionMatchesWorkspaceContext: this exact
	// workspace, a `context` write, from exactly agent hermesExceptionAgentID)
	// and CHE-1300's owner-only CAS (governed_instruction_owner_cas.go).
	// Every other caller is refused when the key is present.
	ExpectedBeforeDigest string `json:"expected_before_digest"`
}

type workspaceRepoRef struct {
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
}

func validateAndNormalizeWorkspaceRepos(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}

	var repos []workspaceRepoRef
	if err := json.Unmarshal(raw, &repos); err != nil {
		return nil, fmt.Errorf("repos must be an array of repository objects: %w", err)
	}

	normalized := make([]workspaceRepoRef, 0, len(repos))
	seen := make(map[string]struct{}, len(repos))
	for i, repo := range repos {
		repo.URL = strings.TrimSpace(repo.URL)
		repo.Description = strings.TrimSpace(repo.Description)
		if repo.URL == "" {
			return nil, fmt.Errorf("repos[%d]: url is required", i)
		}
		if !isValidGitRepoURL(repo.URL) {
			return nil, fmt.Errorf("repos[%d]: url must be a valid http(s) or ssh git URL", i)
		}
		if _, ok := seen[repo.URL]; ok {
			continue
		}
		seen[repo.URL] = struct{}{}
		normalized = append(normalized, repo)
	}

	out, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func validateCommitAuthorAppSetting(value any) error {
	config, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	v, present := config["commit_author_app"]
	if !present {
		return nil
	}
	if _, isBool := v.(bool); !isBool {
		return errors.New("commit_author_app must be a boolean")
	}
	return nil
}

func (h *Handler) UpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	id := workspaceIDFromURL(r, "id")
	idUUID, ok := parseUUIDOrBadRequest(w, id, "workspace id")
	if !ok {
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var req UpdateWorkspaceRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// CHE-455: this route sits behind RequireWorkspaceRoleFromURL(owner,
	// admin), which trusts X-User-ID — stamped from the agent's owning
	// human even for mat_-authenticated requests — so it does not reject
	// agent actors. Field-scoped on purpose: this endpoint also carries
	// name, settings, repos, issue_prefix, avatar_url, which agent actors
	// may legitimately write; only `context` is governed. Gated on
	// req.Context != nil — the decoded struct field the write below
	// actually branches on — not a raw JSON key lookup, which a
	// case-varied key ("Context") bypasses (encoding/json matches keys to
	// struct fields case-insensitively).
	actorType, actorID := h.resolveActor(r, requestUserID(r), id)

	// CHE-3482: a machine identity needs a passkey-approved action for the
	// context and for the settings the allow table covers. Before every older
	// exception below.
	if refuseMachineCoveredWrite(w, r, actorType, req.Context != nil, workspaceContextAction) {
		return
	}
	if refuseMachineCoveredWrite(w, r, actorType, req.CompactPrompt != nil || req.AutoCompact != nil || req.IdleStartedGuard != nil || req.WakeupsPaused != nil || req.CommitAuthorApp != nil, settingsPatchAction) {
		return
	}

	// CHE-764: a single, human-approved, narrowly-scoped exception to the
	// CHE-455 rule immediately above — see
	// governed_instruction_hermes_exception.go for the full predicate and
	// provenance. This is checked BEFORE the default-deny call so the one
	// permitted (agent, workspace, field) triple never reaches — and is
	// never rejected by — the generic guard; every other request continues
	// straight into the unmodified CHE-455 path below.
	if hermesExceptionIdentityMatches(actorType, actorID) && hermesExceptionMatchesWorkspaceContext(id, req.Context != nil) {
		var rawFields map[string]json.RawMessage
		if err := json.Unmarshal(bodyBytes, &rawFields); err != nil || !hermesExceptionOnlyAllowedKeys(rawFields, "context", "expected_before_digest") {
			writeError(w, http.StatusBadRequest, "this request may only include context and expected_before_digest")
			return
		}
		result, reason, swapErr := h.hermesExceptionVerifyAndSwapWorkspaceContext(r.Context(), r, id, hermesExceptionRequest{
			NewContent:           *req.Context,
			ExpectedBeforeDigest: req.ExpectedBeforeDigest,
		})
		logHermesExceptionOutcome(r, actorID, "workspace.context", id, result, reason, swapErr)
		if failedAudit(w, r, swapErr, "workspace.context") {
			return
		}
		if reason != hermesExceptionRejectNone {
			hermesExceptionWriteRejection(w, r, reason, swapErr)
			return
		}
		ws, err := h.Queries.GetWorkspace(r.Context(), idUUID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to reload workspace after hermes exception write")
			return
		}
		resp := h.workspaceToResponse(ws)
		// Publish the same live-update event the ordinary human path emits
		// below (h.publish(protocol.EventWorkspaceUpdated, ...)) so UI
		// clients watching this workspace see the change; the exception path
		// returns before reaching that call (security review finding,
		// CHE-764).
		h.publish(protocol.EventWorkspaceUpdated, id, "agent", actorID, map[string]any{"workspace": resp})
		writeJSON(w, http.StatusOK, map[string]any{
			"workspace":     resp,
			"before_digest": result.BeforeDigest,
			"after_digest":  result.AfterDigest,
		})
		return
	}

	var rawFields map[string]json.RawMessage
	_ = json.Unmarshal(bodyBytes, &rawFields) // body already decoded into req above

	// CHE-1862: the vote receipt entry; only a human reaches it.
	if voteEntered(actorType, req.Context != nil, rawFields) {
		h.ownerCASUpdateWorkspace(w, r, id, actorType, actorID, rawFields)
		return
	}

	// CHE-1300: owner-only atomic CAS, entered by the digest key. After the
	// guard above so a machine actor never reaches it.
	if ownerCASRequested(rawFields) {
		h.ownerCASUpdateWorkspace(w, r, id, actorType, actorID, rawFields)
		return
	}

	params := db.UpdateWorkspaceParams{
		ID: idUUID,
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		params.Name = pgtype.Text{String: name, Valid: true}
	}
	if req.Description != nil {
		params.Description = pgtype.Text{String: *req.Description, Valid: true}
	}
	if req.Context != nil {
		params.Context = pgtype.Text{String: *req.Context, Valid: true}
	}
	if req.Settings != nil {
		// What depends on the stored settings (the pause guard, the PR merge
		// switch) is decided under the workspace row lock in saveWorkspace.
		if err := errors.Join(validateCompactConfig(req.Settings), validateAskGuardSetting(req.Settings), validateLongThreadSettings(req.Settings), validateAskLoopBackSetting(req.Settings), validateDecisionAskParkSetting(req.Settings), validateHeldSettingModeSetting(req.Settings), validateBlockedDispatchDedupSetting(req.Settings), validateReviewFindingsCategorySetting(req.Settings), validateProviderHoldSetting(req.Settings), validateIncidentResponseSetting(req.Settings), validateGuardPolicySetting(req.Settings), validateAutopilotAssignGateSetting(req.Settings), validateAgentCannotDoSetting(req.Settings), h.validateCannotDoAgents(r.Context(), idUUID, req.Settings), validateCardLintSetting(req.Settings), validateCardThreadSetting(req.Settings), validateServerActionSetting(req.Settings), validateIntakeHoldSetting(req.Settings), validateQuickFirstSetting(req.Settings), validateDesignGuardSetting(req.Settings), validateCommitAuthorAppSetting(req.Settings), ghstack.ValidateSetting(req.Settings), mergequeue.ValidateSetting(req.Settings), queueorder.ValidateSetting(req.Settings)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.CompactPrompt != nil {
		// Only a literal null resets; a value that fails to decode (1e400)
		// must not fall through as nil.
		var prompt any
		err := json.Unmarshal(req.CompactPrompt, &prompt)
		if err == nil {
			err = validateCompactPromptConfig(map[string]any{"compact_prompt": prompt})
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if text, ok := prompt.(string); ok {
			params.CompactPrompt = pgtype.Text{String: text, Valid: true}
		} else {
			params.CompactPromptReset = pgtype.Bool{Bool: true, Valid: true}
		}
	}
	if req.AutoCompact != nil {
		var incoming any
		err := json.Unmarshal(req.AutoCompact, &incoming)
		if err != nil {
			err = errAutoCompactShape
		} else {
			err = validateAutoCompactPatch(incoming)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if incoming == nil {
			params.AutoCompactReset = pgtype.Bool{Bool: true, Valid: true}
		} else {
			params.AutoCompact = clearStalePct(req.AutoCompact)
		}
	}
	if req.HarnessProfile != nil {
		var profile any
		err := json.Unmarshal(req.HarnessProfile, &profile)
		if err == nil {
			err = validateHarnessProfileConfig(map[string]any{"harness_profile": profile})
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if text, ok := profile.(string); ok {
			params.HarnessProfile = pgtype.Text{String: text, Valid: true}
		} else {
			params.HarnessProfileReset = pgtype.Bool{Bool: true, Valid: true}
		}
	}
	if req.IdleStartedGuard != nil {
		// The route admits admins; this switch is the owner's.
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		if err := validateIdleGuardPatch(req.IdleStartedGuard); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		params.IdleStartedGuard = req.IdleStartedGuard
	}
	if req.TimeWakeupSkip != nil {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		if err := validateTimeWakeupSkipPatch(req.TimeWakeupSkip); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		params.TimeWakeupSkip = req.TimeWakeupSkip
	}
	if req.AutoClose != nil {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		if err := validateAutoClosePatch(req.AutoClose); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		params.AutoClose = req.AutoClose
	}
	if req.BlockedRunSkip != nil {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		if err := validateBlockedRunSkipPatch(req.BlockedRunSkip); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		params.BlockedRunSkip = req.BlockedRunSkip
	}
	for _, mode := range []struct {
		key  string
		raw  json.RawMessage
		dest *[]byte
	}{
		{"run_guard", req.RunGuard, &params.RunGuard},
		{"run_budget", req.RunBudget, &params.RunBudget},
		{"wakeup_live_join", req.WakeupLiveJoin, &params.WakeupLiveJoin},
	} {
		if mode.raw == nil {
			continue
		}
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		if err := decisionaction.ValidateModeSetting(mode.key, mode.raw); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		*mode.dest = mode.raw
	}
	if req.AskGuardMode != nil {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		var mode any
		_ = json.Unmarshal(req.AskGuardMode, &mode)
		if _, isString := mode.(string); !isString {
			writeError(w, http.StatusBadRequest, "ask_guard_mode must be off, warn or block")
			return
		}
		if err := validateAskGuardSetting(map[string]any{askguard.SettingKey: mode}); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		params.AskGuardMode = req.AskGuardMode
	}
	if req.DecisionAskPark != nil {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		var mode any
		_ = json.Unmarshal(req.DecisionAskPark, &mode)
		if err := validateDecisionAskParkSetting(map[string]any{decisionAskParkKey: mode}); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		params.DecisionAskPark = req.DecisionAskPark
	}
	// Both field groups reach the update as one settings object that replaces
	// only its own keys (params.MergeQueue).
	fieldPatch := map[string]any{}
	if patch := mergeQueueFieldPatch(req.MergeQueueRouting, req.MergeQueueBindings, req.MergeQueueWatch); len(patch) > 0 {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner"); !ok {
			return
		}
		if err := mergequeue.ValidateSetting(patch); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		maps.Copy(fieldPatch, patch)
	}
	if patch := queueOrderFieldPatch(req.QueueOrder, req.QueueAgingMinutes); len(patch) > 0 {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner", "admin"); !ok {
			return
		}
		if err := queueorder.ValidateSetting(patch); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		maps.Copy(fieldPatch, patch)
	}
	if len(fieldPatch) > 0 {
		merged, _ := json.Marshal(fieldPatch)
		params.MergeQueue = merged
	}
	if req.CommitAuthorApp != nil {
		if _, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner", "admin"); !ok {
			return
		}
		var enabled any
		if err := json.Unmarshal(req.CommitAuthorApp, &enabled); err != nil {
			writeError(w, http.StatusBadRequest, "commit_author_app must be a boolean")
			return
		}
		if _, isBool := enabled.(bool); !isBool {
			writeError(w, http.StatusBadRequest, "commit_author_app must be a boolean")
			return
		}
		params.CommitAuthorApp = req.CommitAuthorApp
	}
	for _, mapping := range []struct {
		field string
		raw   json.RawMessage
		dest  *[]byte
	}{
		{"github_review_members", req.GitHubReviewMembers, &params.GithubReviewMembers},
		{"github_review_authors", req.GitHubReviewAuthors, &params.GithubReviewAuthors},
	} {
		if mapping.raw == nil {
			continue
		}
		clean, err := h.validateGitHubReviewMapping(r.Context(), idUUID, mapping.field, mapping.raw)
		var invalid reviewMappingError
		if errors.As(err, &invalid) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to validate "+mapping.field)
			return
		}
		*mapping.dest = clean
	}
	if req.Repos != nil {
		reposJSON, err := validateAndNormalizeWorkspaceRepos(req.Repos)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		params.Repos = reposJSON
	}
	if req.IssuePrefix != nil {
		prefix, ok := normalizeIssuePrefix(*req.IssuePrefix)
		if !ok {
			writeError(w, http.StatusBadRequest, issuePrefixFormatError)
			return
		}
		if prefix != "" {
			params.IssuePrefix = pgtype.Text{String: prefix, Valid: true}
		}
	}
	if req.AvatarURL != nil {
		// Read the stored value so an unchanged re-send skips revalidation —
		// this handler is the one avatar writer that doesn't already have the
		// row in hand.
		var current string
		if existing, err := h.Queries.GetWorkspace(r.Context(), idUUID); err == nil {
			current = existing.AvatarUrl.String
		}
		accepted, ok := h.acceptAvatarURL(w, r, *req.AvatarURL, current)
		if !ok {
			return
		}
		params.AvatarUrl = pgtype.Text{String: accepted, Valid: true}
	}

	ws, pauseAction, activity, err := h.saveWorkspace(r, params, req.Settings, req.WakeupsPaused, requestUserID(r), actorType, actorID, isGovernedFieldMachineActor(r, actorType))
	var rejected settingsRejectedError
	if errors.Is(err, errBackgroundAgentsHumanOnly) {
		writeBackgroundAgentsRefused(w)
		return
	}
	if errors.Is(err, errSettingsPasskeyRequired) {
		writePasskeyActionRequired(w, settingsPatchAction)
		return
	}
	if errors.Is(err, errCannotDoOwnerOnly) {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if errors.As(err, &rejected) {
		writeError(w, http.StatusBadRequest, rejected.Error())
		return
	}
	if failedAudit(w, r, err, "workspace.update") {
		return
	}
	if err != nil {
		slog.Warn("update workspace failed", append(logger.RequestAttrs(r), "error", err, "workspace_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to update workspace")
		return
	}

	slog.Info("workspace updated", append(logger.RequestAttrs(r), "workspace_id", id)...)
	if pauseAction != "" {
		h.publishWakeupsPauseActivity(ws, actorType, actorID, activity)
	}
	userID := requestUserID(r)
	h.publish(protocol.EventWorkspaceUpdated, uuidToString(ws.ID), "member", userID, map[string]any{"workspace": h.workspaceToResponse(ws)})
	// A rename changes what daemons display; a settings edit changes how they
	// behave — the GitHub master switch and the Co-authored-by toggle are read
	// from this JSONB. Daemons cache settings and have no other way to learn
	// they moved, so both edits have to wake every member's daemons.
	if req.Name != nil || req.Settings != nil || req.CommitAuthorApp != nil {
		if members, err := h.Queries.ListMembers(r.Context(), ws.ID); err == nil {
			userIDs := make([]string, 0, len(members))
			for _, member := range members {
				userIDs = append(userIDs, uuidToString(member.UserID))
			}
			h.notifyDaemonWorkspacesChanged(userIDs...)
		}
	}

	writeJSON(w, http.StatusOK, h.workspaceToResponse(ws))
}

func (h *Handler) ListMembers(w http.ResponseWriter, r *http.Request) {
	workspaceID := chi.URLParam(r, "id")
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}

	members, err := h.Queries.ListMembers(r.Context(), member.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list members")
		return
	}

	resp := make([]MemberResponse, len(members))
	for i, m := range members {
		resp[i] = memberToResponse(m)
	}

	writeJSON(w, http.StatusOK, resp)
}

type MemberWithUserResponse struct {
	ID          string  `json:"id"`
	WorkspaceID string  `json:"workspace_id"`
	UserID      string  `json:"user_id"`
	Role        string  `json:"role"`
	CreatedAt   string  `json:"created_at"`
	Name        string  `json:"name"`
	Email       string  `json:"email"`
	AvatarURL   *string `json:"avatar_url"`
	// ProjectIDs lists a guest's projects. Omitted for other roles, and for
	// guests when a guest is asking.
	ProjectIDs []string `json:"project_ids,omitempty"`
}

func (h *Handler) ListMembersWithUser(w http.ResponseWriter, r *http.Request) {
	workspaceID := workspaceIDFromURL(r, "id")
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}

	members, err := h.Queries.ListMembersWithUser(r.Context(), wsUUID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list members")
		return
	}

	rows, err := h.Queries.ListGuestProjects(r.Context(), wsUUID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list members")
		return
	}
	guestProjects := map[[16]byte][]string{}
	for _, row := range rows {
		guestProjects[row.UserID.Bytes] = append(guestProjects[row.UserID.Bytes], uuidToString(row.ProjectID))
	}
	// A guest sees the members, itself, and only those guests it shares a
	// project with: guests are often outside people who should not learn of
	// each other. Nobody's projects are listed to a guest.
	requester, _ := ctxMember(r.Context())
	requesterIsGuest := projectaccess.IsGuestRole(requester.Role)
	includeGuests := clientRendersGuestRole(r)
	// Everyone else sees a guest's grants only on projects they can see
	// themselves: a private project's id is not shown outside its members,
	// owners and admins included (MUL-9284).
	var requesterHidden projectaccess.Hidden
	if !requesterIsGuest {
		if requesterHidden, ok = h.requestHiddenProjects(w, r, uuidToString(wsUUID)); !ok {
			return
		}
	}
	visibleGuests := map[[16]byte]bool{requester.UserID.Bytes: true}
	if requesterIsGuest {
		mine := map[string]bool{}
		for _, id := range guestProjects[requester.UserID.Bytes] {
			mine[id] = true
		}
		for userID, ids := range guestProjects {
			for _, id := range ids {
				if mine[id] {
					visibleGuests[userID] = true
					break
				}
			}
		}
	}
	resp := make([]MemberWithUserResponse, 0, len(members))
	for _, m := range members {
		guest := projectaccess.IsGuestRole(m.Role)
		if guest && !includeGuests {
			continue
		}
		if requesterIsGuest && guest && !visibleGuests[m.UserID.Bytes] {
			continue
		}
		item := MemberWithUserResponse{
			ID:          uuidToString(m.ID),
			WorkspaceID: uuidToString(m.WorkspaceID),
			UserID:      uuidToString(m.UserID),
			Role:        m.Role,
			CreatedAt:   timestampToString(m.CreatedAt),
			Name:        m.UserName,
			Email:       m.UserEmail,
			AvatarURL:   h.resolveAvatarURLPtr(textToPtr(m.UserAvatarUrl)),
		}
		if guest && !requesterIsGuest {
			item.ProjectIDs = visibleProjectIDs(requesterHidden, guestProjects[m.UserID.Bytes])
		}
		resp = append(resp, item)
	}

	writeJSON(w, http.StatusOK, resp)
}

type CreateMemberRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
	// ProjectIDs are required for a guest and ignored otherwise.
	ProjectIDs []string `json:"project_ids,omitempty"`
}

func (h *Handler) memberWithUserResponse(member db.Member, user db.User) MemberWithUserResponse {
	return MemberWithUserResponse{
		ID:          uuidToString(member.ID),
		WorkspaceID: uuidToString(member.WorkspaceID),
		UserID:      uuidToString(member.UserID),
		Role:        member.Role,
		CreatedAt:   timestampToString(member.CreatedAt),
		Name:        user.Name,
		Email:       user.Email,
		AvatarURL:   h.resolveAvatarURLPtr(textToPtr(user.AvatarUrl)),
	}
}

// clientRendersGuestRole reports whether the caller declared it can render
// guest rows. Member and invitation lists hide guests from older clients,
// whose role tables have no guest entry and crash on one.
func clientRendersGuestRole(r *http.Request) bool {
	return requestHasClientCapability(r, protocol.AppCapabilityWorkspaceGuestsV1)
}

func normalizeMemberRole(role string) (string, bool) {
	if role == "" {
		return "member", true
	}

	role = strings.TrimSpace(role)
	switch role {
	case "owner", "admin", "member", projectaccess.RoleGuest:
		return role, true
	default:
		return "", false
	}
}

type UpdateMemberRequest struct {
	Role string `json:"role"`
	// ProjectIDs are required when the member becomes a guest.
	ProjectIDs []string `json:"project_ids,omitempty"`
}

func (h *Handler) UpdateMember(w http.ResponseWriter, r *http.Request) {
	workspaceID := workspaceIDFromURL(r, "id")
	requester, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}

	memberID := chi.URLParam(r, "memberId")
	memberUUID, ok := parseUUIDOrBadRequest(w, memberID, "member id")
	if !ok {
		return
	}
	target, err := h.Queries.GetMember(r.Context(), memberUUID)
	if err != nil || uuidToString(target.WorkspaceID) != uuidToString(requester.WorkspaceID) {
		writeError(w, http.StatusNotFound, "member not found")
		return
	}

	var req UpdateMemberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Role) == "" {
		writeError(w, http.StatusBadRequest, "role is required")
		return
	}

	role, valid := normalizeMemberRole(req.Role)
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid member role")
		return
	}

	if (target.Role == "owner" || role == "owner") && requester.Role != "owner" {
		writeError(w, http.StatusForbidden, "insufficient permissions")
		return
	}

	if target.Role == "owner" && role != "owner" {
		members, err := h.Queries.ListMembers(r.Context(), target.WorkspaceID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update member")
			return
		}
		if countOwners(members) <= 1 {
			writeError(w, http.StatusBadRequest, "workspace must have at least one owner")
			return
		}
	}

	wasGuest := projectaccess.IsGuestRole(target.Role)
	toGuest := projectaccess.IsGuestRole(role)
	var updatedMember db.Member
	var guestProjects []pgtype.UUID
	// auditUpdate records member.update. The default path runs it inside the
	// role-change tx (fail-closed); the guest paths run it right after their
	// own revocation tx, since those helpers own that tx.
	auditUpdate := func(ctx context.Context, q *db.Queries, updated db.Member) error {
		return h.writeAudit(ctx, q, r, auditInput{
			Kind: "member.update", WorkspaceID: updated.WorkspaceID, TargetID: updated.ID,
			Before: memberAuditFields(target), After: memberAuditFields(updated),
		})
	}
	switch {
	case toGuest && !wasGuest:
		var admission featureAdmission
		if admission, ok = h.requireGuestAddition(w, r, target.WorkspaceID, "make_guest"); !ok {
			return
		}
		if guestProjects, ok = h.parseGuestProjectIDs(w, r, target.WorkspaceID, req.ProjectIDs); !ok {
			return
		}
		updatedMember, ok = h.demoteMemberToGuest(w, r, requester, target, guestProjects)
		if ok {
			admission.admitted(r.Context())
			if err := auditUpdate(r.Context(), h.Queries, updatedMember); err != nil {
				writeAuditFailure(w, r, err, "member.update")
				return
			}
		}
	case wasGuest && !toGuest:
		updatedMember, ok = h.promoteGuest(w, r, target, role)
		if ok {
			if err := auditUpdate(r.Context(), h.Queries, updatedMember); err != nil {
				writeAuditFailure(w, r, err, "member.update")
				return
			}
		}
	default:
		updatedMember, err = h.updateMemberRoleFrom(r.Context(), target, role, auditUpdate)
		if err != nil {
			if failedAudit(w, r, err, "member.update") {
				return
			}
			writeMemberUpdateError(w, err)
			return
		}
	}
	if !ok {
		return
	}

	h.MembershipCache.Invalidate(r.Context(), uuidToString(target.UserID), workspaceID)

	user, err := h.Queries.GetUser(r.Context(), updatedMember.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load member")
		return
	}

	resp := h.memberWithUserResponse(updatedMember, user)
	userID := requestUserID(r)
	// The event reaches every member, so it carries no projects: a guest's
	// projects are shown per viewer (ListMembersWithUser).
	h.publish(protocol.EventMemberUpdated, uuidToString(requester.WorkspaceID), "member", userID, map[string]any{
		"member": resp,
	})
	if toGuest {
		resp.ProjectIDs = uuidsToStrings(guestProjects)
	}

	writeJSON(w, http.StatusOK, resp)
}

// updateMemberRoleFrom changes a role that neither starts nor ends as guest.
// The row is locked and must still hold target's role: a concurrent change
// (say the member became a guest and gave up its seat) is never overwritten
// by a request decided on the role it had before.
func (h *Handler) updateMemberRoleFrom(ctx context.Context, target db.Member, role string, audit func(context.Context, *db.Queries, db.Member) error) (db.Member, error) {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return db.Member{}, err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if target.Role == "owner" && role != "owner" {
		if err := lockOtherOwner(ctx, qtx, target.WorkspaceID, target.ID); err != nil {
			return db.Member{}, err
		}
	}
	if _, err := lockMemberRole(ctx, qtx, target.ID, target.Role); err != nil {
		return db.Member{}, err
	}
	updated, err := qtx.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: target.ID, Role: role})
	if err != nil {
		return db.Member{}, err
	}
	if audit != nil {
		if err := audit(ctx, qtx, updated); err != nil {
			return db.Member{}, auditWriteError{err}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return db.Member{}, err
	}
	return updated, nil
}

func (h *Handler) DeleteMember(w http.ResponseWriter, r *http.Request) {
	workspaceID := workspaceIDFromURL(r, "id")
	requester, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}

	memberID := chi.URLParam(r, "memberId")
	memberUUID, ok := parseUUIDOrBadRequest(w, memberID, "member id")
	if !ok {
		return
	}
	target, err := h.Queries.GetMember(r.Context(), memberUUID)
	if err != nil || uuidToString(target.WorkspaceID) != uuidToString(requester.WorkspaceID) {
		writeError(w, http.StatusNotFound, "member not found")
		return
	}

	if target.Role == "owner" && requester.Role != "owner" {
		writeError(w, http.StatusForbidden, "insufficient permissions")
		return
	}

	if target.Role == "owner" {
		members, err := h.Queries.ListMembers(r.Context(), target.WorkspaceID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to delete member")
			return
		}
		if countOwners(members) <= 1 {
			writeError(w, http.StatusBadRequest, "workspace must have at least one owner")
			return
		}
	}

	requesterUserID := requestUserID(r)
	result, err := h.removeMemberAudited(r.Context(), r, "member.remove", target.WorkspaceID, target.UserID, target.ID, parseUUID(requesterUserID))
	if errors.Is(err, errLastOwner) {
		writeError(w, http.StatusBadRequest, errLastOwner.Error())
		return
	}
	if err != nil {
		if failedAudit(w, r, err, "member.remove") {
			return
		}
		slog.Warn("delete member failed", append(logger.RequestAttrs(r), "error", err, "member_id", memberID, "workspace_id", workspaceID)...)
		writeError(w, http.StatusInternalServerError, "failed to delete member")
		return
	}
	h.Hub.DisconnectMember(uuidToString(target.WorkspaceID), uuidToString(target.UserID), uuidToString(target.ID))
	h.settleMemberCapacityRelease(r.Context(), uuid.UUID(target.WorkspaceID.Bytes), uuid.UUID(target.ID.Bytes))

	h.MembershipCache.Invalidate(r.Context(), uuidToString(target.UserID), workspaceID)

	wsIDStr := uuidToString(requester.WorkspaceID)
	logRevocation(result, wsIDStr, uuidToString(target.UserID))
	h.publishRevocation(r.Context(), result, wsIDStr, "member", requesterUserID)

	slog.Info("member removed", append(logger.RequestAttrs(r), "member_id", uuidToString(target.ID), "workspace_id", workspaceID, "user_id", uuidToString(target.UserID))...)
	h.publish(protocol.EventMemberRemoved, wsIDStr, "member", requesterUserID, map[string]any{
		"member_id":    uuidToString(target.ID),
		"workspace_id": wsIDStr,
		"user_id":      uuidToString(target.UserID),
	})
	h.notifyDaemonWorkspacesChanged(uuidToString(target.UserID))

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) LeaveWorkspace(w http.ResponseWriter, r *http.Request) {
	workspaceID := workspaceIDFromURL(r, "id")
	member, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}

	if member.Role == "owner" {
		members, err := h.Queries.ListMembers(r.Context(), member.WorkspaceID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to leave workspace")
			return
		}
		if countOwners(members) <= 1 {
			writeError(w, http.StatusBadRequest, "workspace must have at least one owner")
			return
		}
	}

	result, err := h.removeMemberAudited(r.Context(), r, "member.leave", member.WorkspaceID, member.UserID, member.ID, member.UserID)
	if errors.Is(err, errLastOwner) {
		writeError(w, http.StatusBadRequest, errLastOwner.Error())
		return
	}
	if err != nil {
		if failedAudit(w, r, err, "member.leave") {
			return
		}
		slog.Warn("leave workspace failed", append(logger.RequestAttrs(r), "error", err, "workspace_id", workspaceID)...)
		writeError(w, http.StatusInternalServerError, "failed to leave workspace")
		return
	}
	h.Hub.DisconnectMember(uuidToString(member.WorkspaceID), uuidToString(member.UserID), uuidToString(member.ID))
	h.settleMemberCapacityRelease(r.Context(), uuid.UUID(member.WorkspaceID.Bytes), uuid.UUID(member.ID.Bytes))

	h.MembershipCache.Invalidate(r.Context(), uuidToString(member.UserID), workspaceID)

	userID := requestUserID(r)
	logRevocation(result, workspaceID, uuidToString(member.UserID))
	h.publishRevocation(r.Context(), result, workspaceID, "member", userID)

	slog.Info("member removed", append(logger.RequestAttrs(r), "member_id", uuidToString(member.ID), "workspace_id", workspaceID, "user_id", uuidToString(member.UserID))...)
	h.publish(protocol.EventMemberRemoved, workspaceID, "member", userID, map[string]any{
		"member_id":    uuidToString(member.ID),
		"workspace_id": workspaceID,
		"user_id":      uuidToString(member.UserID),
	})
	h.notifyDaemonWorkspacesChanged(uuidToString(member.UserID))

	w.WriteHeader(http.StatusNoContent)
}

// workspaceDeleteLockTimeout bounds every lock wait inside the workspace
// teardown transaction.
//
// The teardown waits on three kinds of lock: the workspace row (FOR UPDATE),
// every chat_session row in the workspace (FOR UPDATE), and the global
// advisory lock 4246 that serialises it against the task_usage_hourly rollup.
// The advisory lock is the dangerous one — it is global and batch-held. A
// rollup tick may hold it for as long as its 25 min scheduler RunTimeout, the
// backfill commands (cmd/backfill_task_usage_hourly, cmd/backfill_codex_usage_cache)
// hold it for an entire run, and before migration 272 a tick whose query was
// cancelled leaked it for the remaining life of its pooled connection.
//
// Waiting on that lock without a cap is what the user sees as "delete does
// nothing": the request never returns, and no layer above it times out — the
// browser/Electron fetch in packages/core/api/client.ts has no deadline and
// the delete dialog stays in its "Deleting…" state forever (MUL-5983). A
// bounded wait turns the same contention into a retryable error.
//
// 10 s is far above the millisecond-scale waits an uncontended teardown sees,
// and short enough to fail while the user is still watching the dialog.
const workspaceDeleteLockTimeout = 10 * time.Second

// workspaceDeleteLockTimeoutOverride, when non-zero, replaces
// workspaceDeleteLockTimeout for the duration of a test. Never read outside
// effectiveWorkspaceDeleteLockTimeout — see workspace_delete_lock_test.go.
var workspaceDeleteLockTimeoutOverride time.Duration

func effectiveWorkspaceDeleteLockTimeout() time.Duration {
	if workspaceDeleteLockTimeoutOverride > 0 {
		return workspaceDeleteLockTimeoutOverride
	}
	return workspaceDeleteLockTimeout
}

// isRetryableLockFailure reports whether err is one of the two transient lock
// outcomes a teardown can hit: lock_not_available (55P03), which is what
// `SET LOCAL lock_timeout` raises when a wait exceeds its budget, and
// deadlock_detected (40P01), which the owner-row locks can hit against a
// concurrent task update that takes the same locks in the opposite order (task
// row first, then its owner). Neither says anything about the workspace itself:
// the transaction rolled back untouched and the caller can retry.
func isRetryableLockFailure(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "55P03" || pgErr.Code == "40P01"
	}
	return false
}

// failWorkspaceDelete logs a failed teardown step and writes the response for
// it. A lock timeout or deadlock is transient and retryable, so it answers 503
// with a message the delete dialog can show; every other failure stays a 500.
func failWorkspaceDelete(w http.ResponseWriter, r *http.Request, workspaceID, step string, err error) {
	attrs := append(logger.RequestAttrs(r), "error", err, "workspace_id", workspaceID, "step", step)
	if isRetryableLockFailure(err) {
		slog.Warn("workspace delete blocked by lock contention", attrs...)
		writeError(w, http.StatusServiceUnavailable, "workspace deletion is temporarily blocked by another operation, please try again")
		return
	}
	slog.Warn("workspace delete step failed", attrs...)
	writeError(w, http.StatusInternalServerError, "failed to delete workspace")
}

// workspaceDeleteTaskPageSize bounds one task page: the ids held in this process,
// the array parameter sent back to Postgres, and the row count of a single
// DELETE. A whole workspace's task set is not bounded by anything — one busy
// agent can own millions of historical rows — so it must never be materialized at
// once (MUL-5999 review).
//
// This and workspaceDeleteOwnerPageSize are variables only so the paging tests
// can cross a page boundary without seeding thousands of rows; nothing outside
// tests assigns them.
var workspaceDeleteTaskPageSize int32 = 1000

// workspaceDeleteOwnerPageSize bounds owner enumeration the same way. A workspace
// with a very large agent or issue set must not have its whole id list held here
// either.
var workspaceDeleteOwnerPageSize int32 = 500

// workspaceDeleteVerifyPasses caps how many times a single owner may be swept.
//
// Pass 1 removes what is there; pass 2 confirms the owner came back empty. This is
// a cheap self-check, NOT the concurrency guarantee: a task inserted after the
// final empty scan and before COMMIT would not be caught by any number of passes.
// What closes that window is the in-transaction fence on task writes
// (migration 284) plus the workspace row lock teardown already holds. The passes
// exist so that anything unexpected — a path that somehow bypassed the fence — is
// either cleaned up or turns into a failed, rolled-back teardown rather than a
// tenant with rows left behind.
const workspaceDeleteVerifyPasses = 3

// workspaceDeleteMaxRestarts caps how often one delete rolls back and starts again
// because a task page named an issue it had not locked. Past the cap the delete
// fails closed with the workspace intact.
const workspaceDeleteMaxRestarts = 3

// deleteWorkspaceTasks removes every agent_task_queue row a workspace owns,
// together with the rows that hang off those tasks, in bounded keyset pages.
//
// Shape, and why:
//
//   - One owner key per query. agent_task_queue has no workspace_id and all three
//     ownership paths must stay (nothing enforces that a task's agent, runtime and
//     issue share a workspace), but combining them in one statement — as the
//     previous three-way OR, as a UNION of joins, or as `= ANY(array)` over a
//     whole workspace's agents — leaves the planner estimating a proportional
//     share of the global table and choosing a Seq Scan.
//   - Keyset pages, so the SCAN is bounded and not just the result. Each page is
//     an index range scan that resumes where the previous one stopped. Bounding
//     only the result (`ORDER BY id LIMIT n` with no id in the index) puts a Sort
//     over the owner's whole task set in front of every page, which costs roughly
//     O(N² / page) for a busy owner.
//   - Row locks, not a read snapshot. Each page takes FOR UPDATE, so under READ
//     COMMITTED Postgres re-checks ownership after acquiring each lock: a task a
//     concurrent commit already moved elsewhere is skipped rather than deleted on
//     a stale claim, and a task we locked cannot move before we delete it.
//   - Children first, in the application layer. DetachTaskBatchReferences breaks
//     inbound references and DeleteTaskBatch removes task_usage, task_message,
//     task_token, the two outbound card tables and chat_draft_restore before the
//     task rows themselves. The legacy FK cascades stay a safety net only.
//
// Late arrivals are handled by the fence, not here: migration 284 makes every task
// write take FOR KEY SHARE on its owners' workspace rows, which conflicts with the
// FOR UPDATE that LockWorkspaceForDelete holds for this whole transaction.
func deleteWorkspaceTasks(ctx context.Context, qtx *db.Queries, workspaceID pgtype.UUID) error {
	ownerKinds := []struct {
		label          string
		ownerFirstPage func(context.Context, int32) ([]pgtype.UUID, error)
		ownerPage      func(context.Context, pgtype.UUID, int32) ([]pgtype.UUID, error)
		taskFirstPage  func(context.Context, pgtype.UUID, int32) ([]pgtype.UUID, error)
		taskPage       func(context.Context, pgtype.UUID, pgtype.UUID, int32) ([]pgtype.UUID, error)
		sweepAgent     bool
	}{
		{
			label: "agent",
			ownerFirstPage: func(ctx context.Context, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListWorkspaceAgentIDFirstPage(ctx, db.ListWorkspaceAgentIDFirstPageParams{
					WorkspaceID: workspaceID, Limit: limit,
				})
			},
			ownerPage: func(ctx context.Context, cursor pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListWorkspaceAgentIDPage(ctx, db.ListWorkspaceAgentIDPageParams{
					WorkspaceID: workspaceID, ID: cursor, Limit: limit,
				})
			},
			taskFirstPage: func(ctx context.Context, owner pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListTaskIDsByAgentFirstPage(ctx, db.ListTaskIDsByAgentFirstPageParams{
					AgentID: owner, Limit: limit,
				})
			},
			taskPage: func(ctx context.Context, owner, cursor pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListTaskIDsByAgentPage(ctx, db.ListTaskIDsByAgentPageParams{
					AgentID: owner, ID: cursor, Limit: limit,
				})
			},
			// The third explicit task_token path. workspace_id (leaf data) and
			// task_id (DeleteTaskBatch) leave one shape uncovered: a token whose
			// own workspace_id points at a neighbour while its agent lives here.
			sweepAgent: true,
		},
		{
			label: "issue",
			ownerFirstPage: func(ctx context.Context, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListWorkspaceIssueIDFirstPage(ctx, db.ListWorkspaceIssueIDFirstPageParams{
					WorkspaceID: workspaceID, Limit: limit,
				})
			},
			ownerPage: func(ctx context.Context, cursor pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListWorkspaceIssueIDPage(ctx, db.ListWorkspaceIssueIDPageParams{
					WorkspaceID: workspaceID, ID: cursor, Limit: limit,
				})
			},
			taskFirstPage: func(ctx context.Context, owner pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListTaskIDsByIssueFirstPage(ctx, db.ListTaskIDsByIssueFirstPageParams{
					IssueID: owner, Limit: limit,
				})
			},
			taskPage: func(ctx context.Context, owner, cursor pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListTaskIDsByIssuePage(ctx, db.ListTaskIDsByIssuePageParams{
					IssueID: owner, ID: cursor, Limit: limit,
				})
			},
		},
		{
			label: "runtime",
			ownerFirstPage: func(ctx context.Context, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListWorkspaceRuntimeIDFirstPage(ctx, db.ListWorkspaceRuntimeIDFirstPageParams{
					WorkspaceID: workspaceID, Limit: limit,
				})
			},
			ownerPage: func(ctx context.Context, cursor pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListWorkspaceRuntimeIDPage(ctx, db.ListWorkspaceRuntimeIDPageParams{
					WorkspaceID: workspaceID, ID: cursor, Limit: limit,
				})
			},
			taskFirstPage: func(ctx context.Context, owner pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListTaskIDsByRuntimeFirstPage(ctx, db.ListTaskIDsByRuntimeFirstPageParams{
					RuntimeID: owner, Limit: limit,
				})
			},
			taskPage: func(ctx context.Context, owner, cursor pgtype.UUID, limit int32) ([]pgtype.UUID, error) {
				return qtx.ListTaskIDsByRuntimePage(ctx, db.ListTaskIDsByRuntimePageParams{
					RuntimeID: owner, ID: cursor, Limit: limit,
				})
			},
		},
	}

	// Every issue any task page will touch is locked here, once and in ascending
	// order, before the first task row of the first page. A page that met a new
	// issue later would lock it while the delete holds the rows of earlier pages,
	// against a writer that holds that issue and waits on one of those rows.
	held := make(map[pgtype.UUID]struct{})
	for _, kind := range ownerKinds {
		if err := discoverTaskIssues(ctx, qtx, kind.ownerFirstPage, kind.ownerPage, kind.taskFirstPage, kind.taskPage, held); err != nil {
			return err
		}
	}
	heldIDs := make([]pgtype.UUID, 0, len(held))
	for id := range held {
		heldIDs = append(heldIDs, id)
	}
	heldIDs = service.MergeSortedUUIDs(heldIDs, nil)
	if err := qtx.LockIssuesByID(ctx, heldIDs); err != nil {
		return fmt.Errorf("lock issues of every task page: %w", err)
	}

	for _, kind := range ownerKinds {
		owners, err := kind.ownerFirstPage(ctx, workspaceDeleteOwnerPageSize)
		if err != nil {
			return fmt.Errorf("list workspace %ss: %w", kind.label, err)
		}
		for len(owners) > 0 {
			for _, ownerID := range owners {
				if err := sweepTasksForOwner(ctx, kind.label, ownerID,
					kind.taskFirstPage, kind.taskPage,
					func(ctx context.Context, ids []pgtype.UUID) ([]pgtype.UUID, error) {
						return lockTaskPageIssuesFirst(ctx, qtx, ownerID, ids, held)
					},
					qtx.DetachTaskBatchReferences, qtx.DeleteTaskBatch); err != nil {
					return err
				}
				if kind.sweepAgent {
					if err := qtx.DeleteTaskTokensByAgent(ctx, ownerID); err != nil {
						return fmt.Errorf("delete task tokens by agent: %w", err)
					}
				}
			}
			if owners, err = kind.ownerPage(ctx, owners[len(owners)-1], workspaceDeleteOwnerPageSize); err != nil {
				return fmt.Errorf("list workspace %ss: %w", kind.label, err)
			}
		}
	}

	return nil
}

// issuesWidenedError reports that a task page names issues the page did not lock
// before it locked its task rows: a run created after the issue lock query names a
// task of the page as its parent, on an issue nobody holds. The page must not lock
// that issue while it holds task rows, so the teardown rolls back, which releases
// every lock, and starts again with these issues locked first.
type issuesWidenedError struct{ IDs []pgtype.UUID }

func (e *issuesWidenedError) Error() string {
	return fmt.Sprintf("task page names %d issue(s) it did not lock first", len(e.IDs))
}

// discoverTaskIssues reads every task page of every owner of one kind, locks
// nothing, and adds the issues the deletion of each page touches to held.
func discoverTaskIssues(
	ctx context.Context,
	qtx *db.Queries,
	ownerFirstPage func(context.Context, int32) ([]pgtype.UUID, error),
	ownerPage func(context.Context, pgtype.UUID, int32) ([]pgtype.UUID, error),
	taskFirstPage func(context.Context, pgtype.UUID, int32) ([]pgtype.UUID, error),
	taskPage func(context.Context, pgtype.UUID, pgtype.UUID, int32) ([]pgtype.UUID, error),
	held map[pgtype.UUID]struct{},
) error {
	owners, err := ownerFirstPage(ctx, workspaceDeleteOwnerPageSize)
	if err != nil {
		return fmt.Errorf("discover task issues: list owners: %w", err)
	}
	for len(owners) > 0 {
		for _, ownerID := range owners {
			ids, err := taskFirstPage(ctx, ownerID, workspaceDeleteTaskPageSize)
			for err == nil && len(ids) > 0 {
				var issueIDs []pgtype.UUID
				if issueIDs, err = qtx.ListIssueIDsOfTaskBatch(ctx, ids); err != nil {
					break
				}
				for _, id := range issueIDs {
					held[id] = struct{}{}
				}
				ids, err = taskPage(ctx, ownerID, ids[len(ids)-1], workspaceDeleteTaskPageSize)
			}
			if err != nil {
				return fmt.Errorf("discover task issues: %w", err)
			}
		}
		if owners, err = ownerPage(ctx, owners[len(owners)-1], workspaceDeleteOwnerPageSize); err != nil {
			return fmt.Errorf("discover task issues: list owners: %w", err)
		}
	}
	return nil
}

// lockTaskPageIssuesFirst prepares one task page in the order every other writer
// uses: the issues first, then the run rows. AuthorizeElevatedOp holds a run's
// issue and then waits on the run row, so a page that held run rows (its own or
// an earlier page's) and then asked for another issue would be aborted with 40P01.
//
// held is every issue the teardown has locked, found by discoverTaskIssues before
// the first page. A page never locks an issue itself:
//
//  1. The issues of the page's tasks and of their children are read. One that is
//     not in held was created after the discovery.
//  2. The task rows are locked; a row that moved to another owner or is gone drops
//     out of the returned ids.
//  3. The children of the locked rows are read again, for a child created after
//     step 1.
//
// At step 1 or 3 an issue outside held makes the page return an issuesWidenedError
// without locking it, and the teardown rolls back, which releases every lock, and
// starts again with those issues locked first.
func lockTaskPageIssuesFirst(ctx context.Context, qtx *db.Queries, ownerID pgtype.UUID, pageIDs []pgtype.UUID, held map[pgtype.UUID]struct{}) ([]pgtype.UUID, error) {
	unheldOf := func(ids []pgtype.UUID) []pgtype.UUID {
		var unheld []pgtype.UUID
		for _, id := range ids {
			if _, ok := held[id]; !ok {
				unheld = append(unheld, id)
			}
		}
		return unheld
	}
	need, err := qtx.ListIssueIDsOfTaskBatch(ctx, pageIDs)
	if err != nil {
		return nil, fmt.Errorf("list issues of task page: %w", err)
	}
	if unheld := unheldOf(need); len(unheld) > 0 {
		return nil, &issuesWidenedError{IDs: unheld}
	}
	locked, err := qtx.LockTaskBatch(ctx, db.LockTaskBatchParams{TaskIds: pageIDs, OwnerID: ownerID})
	if err != nil {
		return nil, fmt.Errorf("lock task page: %w", err)
	}
	current, err := qtx.ListIssueIDsOfTaskBatch(ctx, locked)
	if err != nil {
		return nil, fmt.Errorf("list issues of locked task page: %w", err)
	}
	if unheld := unheldOf(current); len(unheld) > 0 {
		return nil, &issuesWidenedError{IDs: unheld}
	}
	return locked, nil
}

// sweepTasksForOwner deletes one owner's tasks, then re-verifies that owner.
//
// Each pass walks the owner's tasks by keyset and deletes each page. A pass that
// deletes nothing means the owner is clean. A later pass that still finds tasks
// means something reached agent_task_queue without going through the fence, which
// is logged and retried; exhausting the passes fails the whole teardown rather
// than committing a workspace with tasks left behind.
func sweepTasksForOwner(
	ctx context.Context,
	label string,
	ownerID pgtype.UUID,
	taskFirstPage func(context.Context, pgtype.UUID, int32) ([]pgtype.UUID, error),
	taskPage func(context.Context, pgtype.UUID, pgtype.UUID, int32) ([]pgtype.UUID, error),
	lockPage func(context.Context, []pgtype.UUID) ([]pgtype.UUID, error),
	detach func(context.Context, []pgtype.UUID) error,
	deletePage func(context.Context, []pgtype.UUID) error,
) error {
	for pass := 1; pass <= workspaceDeleteVerifyPasses; pass++ {
		deleted := 0
		taskIDs, err := taskFirstPage(ctx, ownerID, workspaceDeleteTaskPageSize)
		if err != nil {
			return fmt.Errorf("list tasks by %s: %w", label, err)
		}
		for len(taskIDs) > 0 {
			locked, err := lockPage(ctx, taskIDs)
			if err != nil {
				return fmt.Errorf("lock task page: %w", err)
			}
			if len(locked) > 0 {
				if err := detach(ctx, locked); err != nil {
					return fmt.Errorf("detach task page references: %w", err)
				}
				if err := deletePage(ctx, locked); err != nil {
					return fmt.Errorf("delete task page: %w", err)
				}
				deleted += len(locked)
			}
			if taskIDs, err = taskPage(ctx, ownerID, taskIDs[len(taskIDs)-1], workspaceDeleteTaskPageSize); err != nil {
				return fmt.Errorf("list tasks by %s: %w", label, err)
			}
		}
		if deleted == 0 {
			return nil
		}
		if pass > 1 {
			slog.Warn("workspace delete swept tasks that appeared after the owner was fenced",
				"owner_kind", label, "owner_id", uuidToString(ownerID), "pass", pass, "deleted", deleted)
		}
	}
	return fmt.Errorf("tasks kept appearing for %s %s after %d sweep passes; refusing to commit a partial teardown",
		label, uuidToString(ownerID), workspaceDeleteVerifyPasses)
}

// lockWorkspaceTaskOwners locks every row through which a task can belong to this
// workspace.
//
// Defence in depth on top of the real fence. The fence that closes the
// insert-after-sweep window is migration 284's lock_task_owner_rows, a predicate
// every ownership-writing statement calls in its own WHERE clause: it takes
// FOR KEY SHARE on the workspace rows behind the task's owners and then on the
// owner rows themselves, which conflicts with the FOR UPDATE that
// LockWorkspaceForDelete holds for this whole transaction. Called from the writing
// statement, so it is in the writer's transaction by construction, and independent
// of the legacy foreign keys.
//
// These owner-row locks add a second, narrower barrier — they also block
// ownership-changing UPDATEs of tasks that already exist — and cost nothing to
// hold, since teardown deletes these very rows a few steps later. They are taken
// set-based and return no ids, so a workspace with a huge owner set costs no
// memory here.
//
// The wait is bounded by SET LOCAL lock_timeout, and taking these locks can
// deadlock against a concurrent task update that locks in the opposite order
// (task row, then owner); both outcomes surface as a retryable 503.
func lockWorkspaceTaskOwners(ctx context.Context, qtx *db.Queries, workspaceID pgtype.UUID) error {
	if err := qtx.LockWorkspaceTaskOwnerAgents(ctx, workspaceID); err != nil {
		return fmt.Errorf("lock workspace agents: %w", err)
	}
	if err := qtx.LockWorkspaceTaskOwnerIssues(ctx, workspaceID); err != nil {
		return fmt.Errorf("lock workspace issues: %w", err)
	}
	if err := qtx.LockWorkspaceTaskOwnerRuntimes(ctx, workspaceID); err != nil {
		return fmt.Errorf("lock workspace runtimes: %w", err)
	}
	return nil
}

// DeleteWorkspace refuses machine credentials: a task token or cloud node PAT
// authenticates as its owner, and deleting a workspace takes every issue, doc
// and agent in it, so only a human may do it.
func (h *Handler) DeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	if isMachineCredentialActor(r) {
		writeError(w, http.StatusForbidden, "this endpoint is only available to human actors")
		return
	}
	workspaceID := workspaceIDFromURL(r, "id")

	// Defense in depth: the route is already gated by the
	// RequireWorkspaceRoleFromURL("owner") middleware, but we re-check here
	// so that the handler is safe regardless of how it gets wired up
	// (direct calls in tests, future router refactors, etc.).
	requester, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}
	if requester.Role != "owner" {
		writeError(w, http.StatusForbidden, "insufficient permissions")
		return
	}

	// Stop remote work before deleting the only durable session journal.
	// A pending step/cancellation leaves the workspace intact for a safe retry.
	if err := h.prepareQoderWorkspaceDeletion(r.Context(), uuidToString(requester.WorkspaceID)); err != nil {
		writeError(w, http.StatusConflict, "Qoder cleanup is pending; retry workspace deletion shortly")
		return
	}

	// Invalidate membership cache for all workspace members before deletion.
	// After CASCADE deletes the member rows, cache entries become harmless
	// orphans (downstream lookups for the deleted workspace will fail), but
	// proactive invalidation prevents any stale-access window up to TTL.
	var affectedUserIDs []string
	if members, err := h.Queries.ListMembers(r.Context(), requester.WorkspaceID); err == nil {
		affectedUserIDs = make([]string, 0, len(members))
		for _, m := range members {
			userID := uuidToString(m.UserID)
			h.MembershipCache.Invalidate(r.Context(), userID, workspaceID)
			affectedUserIDs = append(affectedUserIDs, userID)
		}
	}

	// The teardown runs in one transaction so the chat_session row locks below
	// are still held when DeleteWorkspace sweeps chat_draft_restore. Without
	// them, FinalizeDeferredCancelledChat could commit a restore for one of
	// these sessions after the sweep's snapshot was taken: the session cascades
	// away, the restore has no FK to follow it (MUL-3515) and no reaper, and the
	// user's prompt is stranded forever (#5219). The finalizer takes the same
	// lock before inserting, so it either blocks until the session is gone and
	// skips the insert, or commits first and the sweep sees its row.
	//
	// The workspace row is locked first, because the session locks only cover
	// sessions that already exist: a CreateChatSession committing inside the
	// delete window would otherwise slip in a session nobody locked, and its
	// restore would outlive the cascade the same way. Holding the workspace row
	// FOR UPDATE blocks that insert on its workspace FK (FOR KEY SHARE).
	// A task page can name an issue created after its lock query. The attempt then
	// rolls back, which releases every lock, and runs again with that issue locked
	// first. The restarts are bounded; past the bound the delete fails closed.
	var extraIssueIDs []pgtype.UUID
	var snap *workspaceDeleteSnapshot
	for restarts := 0; ; restarts++ {
		var widened []pgtype.UUID
		var ok bool
		snap, widened, ok = h.deleteWorkspaceAttempt(w, r, requester, workspaceID, extraIssueIDs)
		if ok {
			break
		}
		if len(widened) == 0 {
			return
		}
		if restarts >= workspaceDeleteMaxRestarts {
			failWorkspaceDelete(w, r, workspaceID, "lock task page issues",
				fmt.Errorf("task pages kept naming unlocked issues after %d restarts: %w", restarts, &issuesWidenedError{IDs: widened}))
			return
		}
		extraIssueIDs = service.MergeSortedUUIDs(extraIssueIDs, widened)
	}
	for _, runtimeID := range snap.runtimeIDs {
		h.NotifyRuntimeGone(uuidToString(runtimeID))
	}
	for _, machine := range snap.machines {
		PublishMachineRefresh(r.Context(), h.Queries, h.Bus, machine.MachineOwnerID, machine.DaemonID, pgtype.UUID{}, "", "member", requestUserID(r), "resume")
	}
	h.deleteS3Objects(r.Context(), snap.objectURLs)

	slog.Info("workspace deleted", append(logger.RequestAttrs(r), "workspace_id", workspaceID)...)
	h.publish(protocol.EventWorkspaceDeleted, workspaceID, "member", requestUserID(r), map[string]any{
		"workspace_id": workspaceID,
	})
	h.notifyDaemonWorkspacesChanged(affectedUserIDs...)

	w.WriteHeader(http.StatusNoContent)
}

// workspaceDeleteSnapshot is what a committed delete attempt read for the work
// that follows the commit.
type workspaceDeleteSnapshot struct {
	runtimeIDs []pgtype.UUID
	machines   []db.ListMachinesOfWorkspaceRow
	objectURLs []string
}

// deleteWorkspaceAttempt runs one delete transaction. It returns the snapshot
// when the transaction committed. When a task page named an issue it had not
// locked, it rolls back, writes nothing and returns those issues so the caller
// can run again. On any other failure it writes the response and returns no
// snapshot and no issues.
func (h *Handler) deleteWorkspaceAttempt(w http.ResponseWriter, r *http.Request, requester db.Member, workspaceID string, extraIssueIDs []pgtype.UUID) (*workspaceDeleteSnapshot, []pgtype.UUID, bool) {
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		slog.Warn("begin workspace delete tx failed", append(logger.RequestAttrs(r), "error", err, "workspace_id", workspaceID)...)
		writeError(w, http.StatusInternalServerError, "failed to delete workspace")
		return nil, nil, false
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	var sourceContextAttachmentURLs []string
	var sourceContextIntentURLs []string

	// SET LOCAL is transaction-scoped, so pgxpool hands this connection back
	// out with the default (unbounded) lock_timeout after COMMIT / ROLLBACK.
	// It caps waiting for a lock, not the teardown work itself — deleting a
	// large workspace is allowed to take as long as it takes.
	lockTimeoutMs := int(effectiveWorkspaceDeleteLockTimeout() / time.Millisecond)
	if _, err := tx.Exec(r.Context(), fmt.Sprintf("SET LOCAL lock_timeout = %d", lockTimeoutMs)); err != nil {
		failWorkspaceDelete(w, r, workspaceID, "set lock timeout", err)
		return nil, nil, false
	}

	if _, err := qtx.LockWorkspaceForDelete(r.Context(), requester.WorkspaceID); err != nil {
		failWorkspaceDelete(w, r, workspaceID, "lock workspace", err)
		return nil, nil, false
	}
	// A restart locks the issues the earlier attempt found too late, in id order,
	// before any task row.
	if err := qtx.LockIssuesByID(r.Context(), extraIssueIDs); err != nil {
		failWorkspaceDelete(w, r, workspaceID, "lock issues found by an earlier attempt", err)
		return nil, nil, false
	}
	// Take a best-effort snapshot for post-commit daemon invalidation. Runtime
	// registration does not participate in the workspace delete lock protocol,
	// so PR1 retains the heartbeat lookup as the correctness fallback for a
	// registration that races this snapshot.
	runtimeIDs, err := qtx.ListAgentRuntimeIDsByWorkspace(r.Context(), requester.WorkspaceID)
	if err != nil {
		failWorkspaceDelete(w, r, workspaceID, "list runtimes", err)
		return nil, nil, false
	}

	// The sweep below removes the runtimes and the pauses this workspace set, which
	// can lift a machine pause for the owner's other workspaces. Pause does not take
	// the delete lock, so one can land after this read: note the machines, not the
	// pauses, and refresh their other workspaces after commit regardless.
	machines, err := qtx.ListMachinesOfWorkspace(r.Context(), requester.WorkspaceID)
	if err != nil {
		failWorkspaceDelete(w, r, workspaceID, "list workspace machines", err)
		return nil, nil, false
	}

	if _, err := qtx.LockChatSessionsByWorkspace(r.Context(), requester.WorkspaceID); err != nil {
		failWorkspaceDelete(w, r, workspaceID, "lock chat sessions", err)
		return nil, nil, false
	}
	if sourceContextAttachmentURLs, err = qtx.ListSourceContextAttachmentURLsByWorkspace(r.Context(), requester.WorkspaceID); err != nil {
		failWorkspaceDelete(w, r, workspaceID, "list source context attachment objects", err)
		return nil, nil, false
	}
	if sourceContextIntentURLs, err = qtx.ListSourceContextObjectIntentURLsByWorkspace(r.Context(), requester.WorkspaceID); err != nil {
		failWorkspaceDelete(w, r, workspaceID, "list source context pending objects", err)
		return nil, nil, false
	}

	// Keep the relationship graph in the application layer. Each step is a
	// set-based delete scoped by workspace_id; the legacy cascades remain only
	// as an expand-phase safety net until a later schema contract.
	ctx := r.Context()
	deleteSteps := []struct {
		name string
		run  func() error
	}{
		{
			name: "set teardown mode",
			run:  func() error { return qtx.SetWorkspaceTeardownMode(ctx) },
		},
		{
			// Fences task enqueue / reassignment for the rest of the
			// transaction. Must run before anything sweeps tasks — see
			// lockWorkspaceTaskOwners.
			name: "lock task owners",
			run:  func() error { return lockWorkspaceTaskOwners(ctx, qtx, requester.WorkspaceID) },
		},
		{
			name: "prepare relationship graph",
			run:  func() error { return qtx.PrepareWorkspaceDeletionLinks(ctx, requester.WorkspaceID) },
		},
		{
			// These FK-free intents deliberately survive the transaction so the
			// worker can release every invitation/member seat after local rows
			// disappear. Skipped for self-hosted/unmanaged deployments.
			name: "prepare seat capacity release",
			run: func() error {
				if !h.seatCapacityEnabled() {
					return nil
				}
				if err := qtx.DeleteSeatCapacityConfirmIntentsForWorkspaceDeletion(ctx, requester.WorkspaceID); err != nil {
					return err
				}
				if err := qtx.PrepareSeatCapacityOperationReleasesForWorkspaceDeletion(ctx, requester.WorkspaceID); err != nil {
					return err
				}
				if err := qtx.PrepareSeatCapacityInvitationReleasesForWorkspaceDeletion(ctx, requester.WorkspaceID); err != nil {
					return err
				}
				return qtx.PrepareSeatCapacityMemberReleasesForWorkspaceDeletion(ctx, requester.WorkspaceID)
			},
		},
		{
			name: "delete dm progress follows",
			run:  func() error { return qtx.DeleteDMProgressByWorkspace(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete chat supplements",
			run:  func() error { return qtx.DeleteChatTaskSupplementsByWorkspace(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete chat pins",
			run:  func() error { return qtx.DeleteChatPinnedAgentsByWorkspace(ctx, requester.WorkspaceID) },
		},
		{
			// This is the first stage that touches usage rollups. Keep the
			// global rollup lock out of relationship preparation so unrelated
			// workspaces skip the shortest possible rollup window. This wait
			// is bounded by workspaceDeleteLockTimeout — 4246 is held by
			// batch jobs, so an unbounded wait here is what hangs the delete.
			name: "lock task usage rollup",
			run:  func() error { return qtx.LockTaskUsageRollupForWorkspaceDelete(ctx) },
		},
		{
			// Bounded batches, after the rollup lock because it deletes
			// task_usage. Replaces both the task-keyed arms of the old leaf
			// data statement and the separate whole-workspace task delete.
			name: "delete tasks",
			run:  func() error { return deleteWorkspaceTasks(ctx, qtx, requester.WorkspaceID) },
		},
		{
			name: "delete Qoder Cloud Agents connection",
			run: func() error {
				if _, err := tx.Exec(ctx, `DELETE FROM daemon_token WHERE id IN (SELECT token_id FROM cloud_agent_connection WHERE provider='qoder_cloud' AND workspace_id=$1)`, requester.WorkspaceID); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `DELETE FROM cloud_agent_connection WHERE provider='qoder_cloud' AND workspace_id=$1`, requester.WorkspaceID)
				return err
			},
		},
		{
			name: "delete provider breakers",
			run:  func() error { return qtx.DeleteProviderBreakersForWorkspace(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete provider breaker audit",
			run:  func() error { return qtx.DeleteProviderBreakerAuditForWorkspace(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete leaf data",
			run:  func() error { return qtx.DeleteWorkspaceLeafData(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete autopilot runs",
			run:  func() error { return qtx.DeleteWorkspaceAutopilotRuns(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete autopilot quota reservations",
			run:  func() error { return qtx.DeleteWorkspaceAutopilotQuotaReservations(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete autopilot quota periods",
			run:  func() error { return qtx.DeleteWorkspaceAutopilotQuotaPeriods(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete app tool call quota periods",
			run:  func() error { return qtx.DeleteWorkspaceAppToolCallQuotaPeriods(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete entitlement limit overages",
			run:  func() error { return qtx.DeleteWorkspaceEntitlementLimitOverages(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete entitlement feature attempts",
			run:  func() error { return qtx.DeleteWorkspaceEntitlementFeatureAttempts(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete dashboard range views",
			run:  func() error { return qtx.DeleteWorkspaceDashboardRangeViews(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete chat messages",
			run:  func() error { return qtx.DeleteWorkspaceChatMessages(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete communication roots",
			run:  func() error { return qtx.DeleteWorkspaceCommunicationRoots(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete comments",
			run:  func() error { return deleteWorkspaceComments(ctx, qtx, requester.WorkspaceID) },
		},
		{
			// Teardown mode keeps the triggers from logging the deletes above
			// and below; this clears what normal writes logged before.
			name: "delete search index changes",
			run:  func() error { return qtx.DeleteWorkspaceSearchIndexChanges(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete search access markers",
			run:  func() error { return qtx.DeleteWorkspaceMemberSearchAccess(ctx, requester.WorkspaceID) },
		},
		// Keep source-context object intents after the workspace row is gone.
		// They are the durable retry ledger for an upload that began before the
		// workspace lock but completed after this transaction's immediate object
		// deletion pass. With no attachment left, the reconciler will delete the
		// object and then the intent; deleting the ledger here would make that
		// crash window permanently leak the late object.
		{
			name: "delete source context attachments",
			run:  func() error { return qtx.DeleteSourceContextAttachmentsByWorkspace(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete source contexts",
			run: func() error {
				_, err := qtx.DeleteIssueSourceContextsForWorkspace(ctx, requester.WorkspaceID)
				return err
			},
		},
		{
			name: "delete issue roots",
			run:  func() error { return qtx.DeleteWorkspaceIssueRoots(ctx, requester.WorkspaceID) },
		},
		{
			// issue_status carries no foreign key by project rule, so its rows
			// are swept explicitly. Placed after the issue deletes so no issue
			// row outlives the catalog its status key resolves against.
			// (MUL-6243)
			name: "delete issue statuses",
			run: func() error {
				return qtx.DeleteIssueStatusEntriesForWorkspace(ctx, requester.WorkspaceID)
			},
		},
		{
			// issue_workflow references the status catalog and projects by
			// value only, so it is swept alongside the catalog. (MUL-7420)
			name: "delete issue workflows",
			run: func() error {
				return qtx.DeleteIssueWorkflowsForWorkspace(ctx, requester.WorkspaceID)
			},
		},
		{
			name: "delete issue workflow lint overrides",
			run: func() error {
				return qtx.DeleteIssueWorkflowLintOverridesForWorkspace(ctx, requester.WorkspaceID)
			},
		},
		{
			name: "delete docs",
			run:  func() error { return qtx.DeleteWorkspaceDocs(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete autopilot children",
			run:  func() error { return qtx.DeleteWorkspaceAutopilotChildren(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete autopilots",
			run:  func() error { return qtx.DeleteWorkspaceAutopilots(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete pull requests",
			run:  func() error { return qtx.DeleteWorkspacePullRequests(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete integrations",
			run:  func() error { return qtx.DeleteWorkspaceConnections(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete squads and skills",
			run:  func() error { return qtx.DeleteWorkspaceSquadsAndSkills(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete plugin data",
			run:  func() error { return qtx.DeleteWorkspacePluginData(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete agents",
			run:  func() error { return qtx.DeleteWorkspaceAgents(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete runtimes and projects",
			run:  func() error { return qtx.DeleteWorkspaceRuntimesAndProjects(ctx, requester.WorkspaceID) },
		},
		{
			name: "delete administration data",
			run:  func() error { return qtx.DeleteWorkspaceAdministration(ctx, requester.WorkspaceID) },
		},
		{
			// The one place audit rows may go: the SQL function sets the purge
			// flag inside this tx (CHE-2774).
			name: "delete audit events",
			run: func() error {
				_, err := qtx.AuditWorkspaceDelete(ctx, requester.WorkspaceID)
				return err
			},
		},
		{
			// At this point workspaceMember has resolved → workspaceID is a
			// valid UUID, so reuse the resolved value. The existing final
			// statement also sweeps any expand-phase compatibility leftovers.
			name: "delete workspace",
			run:  func() error { return qtx.DeleteWorkspace(ctx, requester.WorkspaceID) },
		},
	}
	for _, step := range deleteSteps {
		if err := step.run(); err != nil {
			var widened *issuesWidenedError
			if errors.As(err, &widened) {
				return nil, widened.IDs, false
			}
			failWorkspaceDelete(w, r, workspaceID, step.name, err)
			return nil, nil, false
		}
	}

	if err := tx.Commit(r.Context()); err != nil {
		slog.Warn("commit workspace delete failed", append(logger.RequestAttrs(r), "error", err, "workspace_id", workspaceID)...)
		writeError(w, http.StatusInternalServerError, "failed to delete workspace")
		return nil, nil, false
	}
	return &workspaceDeleteSnapshot{
		runtimeIDs: runtimeIDs, machines: machines,
		objectURLs: append(sourceContextAttachmentURLs, sourceContextIntentURLs...),
	}, nil, true
}

// deleteWorkspaceComments deletes the workspace's comments after it locks the
// issues of the runs that name them: the delete nulls those runs' trigger, which
// locks each run's issue, and that issue comes before the run row on every path.
func deleteWorkspaceComments(ctx context.Context, qtx *db.Queries, workspaceID pgtype.UUID) error {
	if err := qtx.LockIssuesOfWorkspaceCommentTasks(ctx, workspaceID); err != nil {
		return err
	}
	return qtx.DeleteWorkspaceComments(ctx, workspaceID)
}
