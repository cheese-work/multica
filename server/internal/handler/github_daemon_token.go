package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type daemonGitHubTokenRequest struct {
	TaskID        string            `json:"task_id"`
	LaunchPath    string            `json:"launch_path"`
	RepositoryID  int64             `json:"repo_id"`
	Permissions   map[string]string `json:"permissions"`
	DaemonSandbox json.RawMessage   `json:"daemon_sandbox"`
}

type daemonGitHubToken struct {
	Value     mint.Secret
	ExpiresAt time.Time
	BotLogin  string
	RepoName  string
}

type daemonGitHubTokenMinter interface {
	Mint(context.Context, int64, int64, mint.Permissions, []string) (daemonGitHubToken, error)
}

type githubAppDaemonTokenMinter struct{}

// githubTokenAdmitter gates the installation tokens handed to agent runs on
// the shared App quota (ghsnapshot.Client). It is the one place the push
// broker, the gh read shim and the read proxy all pass through to get a token.
type githubTokenAdmitter interface {
	AdmitBrokerToken(ctx context.Context, installationID int64, write bool) error
}

func (h *Handler) githubTokenAdmission() githubTokenAdmitter {
	if h.githubTokenAdmitter != nil {
		return h.githubTokenAdmitter
	}
	if h.PRRefresh != nil {
		if c := h.PRRefresh.Client(); c != nil {
			return c
		}
	}
	return nil
}

// daemonGitHubTokenIsWrite reports whether the token can change GitHub data.
// Only the read-only set is ever shed; a push or PR write token is not.
func daemonGitHubTokenIsWrite(permissions map[string]string) bool {
	for _, level := range permissions {
		if level != "read" {
			return true
		}
	}
	return false
}

// admitDaemonGitHubToken asks the quota gate about one installation. It
// returns the wait and true when a read token must be refused; any other
// answer admits, so a quota-read problem never blocks a run.
func admitDaemonGitHubToken(ctx context.Context, admitter githubTokenAdmitter, installationID int64, permissions map[string]string) (time.Duration, bool) {
	if admitter == nil {
		return 0, false
	}
	var rl *ghsnapshot.RateLimitError
	if err := admitter.AdmitBrokerToken(ctx, installationID, daemonGitHubTokenIsWrite(permissions)); errors.As(err, &rl) && rl.Shed {
		return rl.RetryAfter, true
	}
	return 0, false
}

const (
	mintStageNewMinter         = "new_minter"
	mintStageMint              = "mint"
	mintStageMintScope         = "mint_scope"
	mintStageRepoFullName      = "repo_full_name"
	mintStageRepoNotConfigured = "repo_not_configured"
	mintStageAppLogin          = "app_login"
)

type daemonMintError struct {
	stage          string
	upstreamOp     string
	upstreamStatus int
	upstreamReason string
}

func (e *daemonMintError) Error() string {
	return "daemon github token mint failed at stage " + e.stage
}

func (e *daemonMintError) refusalMessage(attemptsSummary string) string {
	parts := []string{"mint_stage=" + e.stage}
	if e.upstreamOp != "" {
		parts = append(parts, "upstream_op="+e.upstreamOp)
	}
	if e.upstreamStatus > 0 {
		parts = append(parts, fmt.Sprintf("upstream_status=%d", e.upstreamStatus))
	}
	if e.upstreamReason != "" {
		parts = append(parts, "upstream_reason="+e.upstreamReason)
	}
	if attemptsSummary != "" {
		parts = append(parts, "installation_attempts="+attemptsSummary)
	}
	return fmt.Sprintf("GitHub App token mint failed (%s)", strings.Join(parts, ", "))
}

func sanitizeUpstreamOp(op string) string {
	switch op {
	case "mint", "mint scope", "mint scope; revoke failed, token may be live", "repository identity", "app identity":
		return op
	default:
		return "unknown"
	}
}

func sanitizeUpstreamReason(reason string) string {
	switch reason {
	case "rate_limit", "permissions", "repository_ids":
		return reason
	default:
		return ""
	}
}

func wrapDaemonMintErr(stage string, err error) *daemonMintError {
	out := &daemonMintError{stage: stage}
	var up *mint.UpstreamError
	if errors.As(err, &up) && up != nil {
		out.upstreamOp = sanitizeUpstreamOp(up.Op)
		out.upstreamStatus = up.Status
		out.upstreamReason = sanitizeUpstreamReason(up.Reason)
		if stage == mintStageMint && strings.HasPrefix(up.Op, "mint scope") {
			out.stage = mintStageMintScope
		}
	}
	return out
}

func classifyDaemonMintError(err error) *daemonMintError {
	var dm *daemonMintError
	if errors.As(err, &dm) && dm != nil {
		return dm
	}
	var up *mint.UpstreamError
	if errors.As(err, &up) && up != nil {
		stage := mintStageMint
		switch {
		case strings.HasPrefix(up.Op, "mint scope"):
			stage = mintStageMintScope
		case up.Op == "repository identity":
			stage = mintStageRepoFullName
		case up.Op == "app identity":
			stage = mintStageAppLogin
		}
		return &daemonMintError{
			stage:          stage,
			upstreamOp:     sanitizeUpstreamOp(up.Op),
			upstreamStatus: up.Status,
			upstreamReason: sanitizeUpstreamReason(up.Reason),
		}
	}
	return &daemonMintError{stage: mintStageMint}
}

type installationMintAttempt struct {
	installationID int64
	err            *daemonMintError
}

func daemonMintErrorPriority(err *daemonMintError) int {
	if err == nil {
		return 0
	}
	switch err.stage {
	case mintStageAppLogin:
		return 60
	case mintStageRepoNotConfigured:
		return 50
	case mintStageRepoFullName:
		return 40
	case mintStageMintScope:
		return 30
	case mintStageMint:
		switch {
		case err.upstreamReason == "rate_limit" || err.upstreamReason == "permissions" ||
			err.upstreamStatus == http.StatusForbidden || err.upstreamStatus == http.StatusTooManyRequests ||
			err.upstreamStatus >= http.StatusInternalServerError:
			return 25
		case err.upstreamReason == "repository_ids" || err.upstreamStatus == http.StatusNotFound:
			return 20
		default:
			return 22
		}
	case mintStageNewMinter:
		return 10
	default:
		return 15
	}
}

func selectBestDaemonMintError(attempts []installationMintAttempt) *daemonMintError {
	var best *daemonMintError
	bestPriority := -1
	for _, attempt := range attempts {
		if p := daemonMintErrorPriority(attempt.err); p > bestPriority {
			best = attempt.err
			bestPriority = p
		}
	}
	return best
}

func formatInstallationMintAttempts(attempts []installationMintAttempt) string {
	const maxEntries = 8
	limit := min(len(attempts), maxEntries)
	parts := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		a := attempts[i]
		entry := fmt.Sprintf("%d:%s:%d", a.installationID, a.err.stage, a.err.upstreamStatus)
		if a.err.upstreamReason != "" {
			entry += ":" + a.err.upstreamReason
		}
		parts = append(parts, entry)
	}
	if len(attempts) > maxEntries {
		parts = append(parts, fmt.Sprintf("+%d_more", len(attempts)-maxEntries))
	}
	return strings.Join(parts, ";")
}

func (githubAppDaemonTokenMinter) Mint(ctx context.Context, installationID, repositoryID int64, permissions mint.Permissions, configuredRepos []string) (daemonGitHubToken, error) {
	minter, err := mint.NewGitHubMinter(mint.GitHubConfig{
		BaseURL: githubAPIBase, AppID: strings.TrimSpace(os.Getenv("GITHUB_APP_ID")),
		InstallationID: installationID, PrivateKeyPEM: []byte(strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY"))),
		HTTPClient: githubHTTPClient,
	})
	if err != nil {
		return daemonGitHubToken{}, &daemonMintError{stage: mintStageNewMinter}
	}
	token, err := minter.Mint(ctx, repositoryID, permissions)
	if err != nil {
		return daemonGitHubToken{}, wrapDaemonMintErr(mintStageMint, err)
	}
	revoke := func() { _ = minter.Revoke(ctx, token.Value) }
	fullName := strings.TrimSpace(token.RepositoryFullName)
	if fullName == "" {
		fullName, err = minter.RepositoryFullName(ctx, token.Value, repositoryID)
		if err != nil {
			revoke()
			return daemonGitHubToken{}, wrapDaemonMintErr(mintStageRepoFullName, err)
		}
	}
	configured := false
	for _, repo := range configuredRepos {
		if strings.EqualFold(fullName, repo) {
			configured = true
			break
		}
	}
	if !configured {
		revoke()
		return daemonGitHubToken{}, &daemonMintError{stage: mintStageRepoNotConfigured}
	}
	botLogin, err := minter.AppLogin(ctx)
	if err != nil {
		revoke()
		return daemonGitHubToken{}, wrapDaemonMintErr(mintStageAppLogin, err)
	}
	return daemonGitHubToken{Value: token.Value, ExpiresAt: token.ExpiresAt, BotLogin: botLogin, RepoName: fullName}, nil
}

func (h *Handler) RequestDaemonGitHubToken(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "id"))
	repoID := int64(0)
	outcome := "refused"
	tokenHash := ""
	mintStage := ""
	upstreamOp := ""
	upstreamStatus := 0
	upstreamReason := ""
	installationAttempts := ""
	skippedInstallations := -1
	defer func() {
		attrs := []any{"task_id", taskID, "repo_id", repoID, "outcome", outcome}
		if tokenHash != "" {
			attrs = append(attrs, "token_sha256_prefix", tokenHash)
		}
		if skippedInstallations >= 0 {
			attrs = append(attrs, "skipped_installations", skippedInstallations)
		}
		if mintStage != "" {
			attrs = append(attrs, "mint_stage", mintStage, "upstream_status", upstreamStatus)
			if upstreamOp != "" {
				attrs = append(attrs, "upstream_op", upstreamOp)
			}
			if upstreamReason != "" {
				attrs = append(attrs, "upstream_reason", upstreamReason)
			}
		}
		if installationAttempts != "" {
			attrs = append(attrs, "installation_attempts", installationAttempts)
		}
		slog.InfoContext(r.Context(), "daemon GitHub token request", attrs...)
	}()
	refuse := func(reason string) {
		writeError(w, http.StatusForbidden, reason)
	}
	if middleware.DaemonAuthPathFromContext(r.Context()) != middleware.DaemonAuthPathDaemonToken {
		refuse("daemon token authentication is required; retry with the runtime daemon credential")
		return
	}
	if strings.TrimSpace(os.Getenv("MULTICA_GITHUB_TOKEN_SOURCE")) != "on" {
		refuse("server GitHub token source is disabled; enable MULTICA_GITHUB_TOKEN_SOURCE only after the approved rollout")
		return
	}
	var req daemonGitHubTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body; send task_id, launch_path, repo_id, permissions and daemon_sandbox")
		return
	}
	repoID = req.RepositoryID
	if taskID == "" || req.TaskID != taskID {
		refuse("task id does not match the route; retry using the routed task id")
		return
	}
	if repoID <= 0 || !daemonGitHubTokenPermissionsAllowed(req.Permissions) {
		refuse("repository id or permissions are outside the supported read/push scope; request a configured repository and a permission subset")
		return
	}
	workspaceID := middleware.DaemonWorkspaceIDFromContext(r.Context())
	daemonID := middleware.DaemonIDFromContext(r.Context())
	if workspaceID == "" || daemonID == "" {
		refuse("authenticated runtime identity is missing; re-register the daemon and retry")
		return
	}
	taskUUID := parseUUID(taskID)
	task, err := h.Queries.GetAgentTask(r.Context(), taskUUID)
	if err != nil || task.Status != "running" || !task.RuntimeID.Valid || !daemonGitHubTokenLaunchPathRouted(task, req.LaunchPath) {
		refuse("task is not running on this routed launch path; retry after the task is dispatched to this runtime")
		return
	}
	workspaceUUID, err := util.ParseUUID(workspaceID)
	if err != nil {
		refuse("daemon workspace identity is invalid; re-register the daemon")
		return
	}
	_, err = h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{WorkspaceID: workspaceUUID, ID: task.IssueID})
	if err != nil {
		refuse("task is not in the authenticated workspace; use a task dispatched from this workspace")
		return
	}
	runtime, err := h.getAgentRuntime(r.Context(), obsmetrics.RuntimeLookupSourceTask, task.RuntimeID)
	if err != nil || runtime.WorkspaceID != workspaceUUID || !runtime.DaemonID.Valid || runtime.DaemonID.String != daemonID {
		refuse("task is not assigned to a runtime owned by this daemon; retry after runtime dispatch")
		return
	}
	if !h.daemonGitHubTokenRuntimeLive(r.Context(), runtime) {
		refuse("runtime heartbeat is older than 90 seconds; wait for a fresh heartbeat and retry")
		return
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal(runtime.Metadata, &metadata) != nil || !daemonSandboxAttestationValid(metadata["daemon_sandbox"], req.DaemonSandbox) {
		refuse("stored daemon_sandbox is missing, unsafe or differs from the request; update daemon registration and retry")
		return
	}
	workspace, err := h.Queries.GetWorkspace(r.Context(), workspaceUUID)
	if err != nil {
		refuse("workspace repository configuration is unavailable; retry after workspace configuration is restored")
		return
	}
	configuredRepos := workspaceGitHubRepos(workspace.Repos)
	if len(configuredRepos) == 0 {
		refuse("repository is not configured in this workspace; choose a workspace repository")
		return
	}
	installations, err := h.Queries.ListGitHubInstallationsByWorkspace(r.Context(), workspaceUUID)
	if err != nil {
		refuse("workspace GitHub installation is unavailable; retry after installation state is restored")
		return
	}
	minter := h.githubDaemonTokenMinter
	if minter == nil {
		minter = githubAppDaemonTokenMinter{}
	}
	var token daemonGitHubToken
	var minted bool
	skippedInstallations = 0
	attempts := make([]installationMintAttempt, 0, len(installations))
	admitter := h.githubTokenAdmission()
	var shedWait time.Duration
	for _, installation := range installations {
		if !workspaceHasGitHubOwner(configuredRepos, installation.AccountLogin) || !h.githubInstallationAllowed(installation) {
			skippedInstallations++
			continue
		}
		if wait, shed := admitDaemonGitHubToken(r.Context(), admitter, installation.InstallationID, req.Permissions); shed {
			shedWait = max(shedWait, wait)
			continue
		}
		candidate, mintErr := minter.Mint(r.Context(), installation.InstallationID, repoID, mint.Permissions(req.Permissions), configuredRepos)
		if mintErr == nil {
			token = candidate
			minted = true
			break
		}
		attempts = append(attempts, installationMintAttempt{
			installationID: installation.InstallationID,
			err:            classifyDaemonMintError(mintErr),
		})
	}
	if !minted && len(attempts) == 0 && shedWait > 0 {
		outcome = "shed"
		seconds := int(shedWait.Seconds() + 0.999)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("GitHub App quota is below the write-headroom floor; read tokens resume in about %ds. Push and PR writes are not affected.", seconds))
		return
	}
	if !minted {
		if bestErr := selectBestDaemonMintError(attempts); bestErr != nil {
			mintStage = bestErr.stage
			upstreamOp = bestErr.upstreamOp
			upstreamStatus = bestErr.upstreamStatus
			upstreamReason = bestErr.upstreamReason
			if len(attempts) > 1 {
				installationAttempts = formatInstallationMintAttempts(attempts)
			}
			refuse(bestErr.refusalMessage(installationAttempts))
			return
		}
		refuse(fmt.Sprintf("no allowed GitHub App installation covers the configured repository (skipped_installations=%d); connect or select the matching workspace installation", skippedInstallations))
		return
	}
	sum := sha256.Sum256([]byte(token.Value.Reveal()))
	tokenHash = hex.EncodeToString(sum[:])[:8]
	outcome = "minted"
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token.Value.Reveal(), "expires_at": token.ExpiresAt.UTC(), "bot_login": token.BotLogin,
	})
}

func (h *Handler) daemonGitHubTokenRuntimeLive(ctx context.Context, runtime db.AgentRuntime) bool {
	if runtime.Status != "online" || !runtime.LastSeenAt.Valid {
		return false
	}
	runtimeID := uuidToString(runtime.ID)
	if h.LivenessStore != nil && h.LivenessStore.Available() {
		alive, ok := h.LivenessStore.IsAliveBatch(ctx, []string{runtimeID})
		if ok {
			return alive[runtimeID]
		}
	}
	now := time.Now
	if h.githubDaemonTokenNow != nil {
		now = h.githubDaemonTokenNow
	}
	return daemonGitHubTokenLastSeenLive(runtime.LastSeenAt.Time, now())
}

func daemonGitHubTokenLastSeenLive(lastSeen, now time.Time) bool {
	return !lastSeen.Before(now.Add(-runtimeLivenessTTL))
}

func workspaceGitHubRepos(raw []byte) []string {
	var repos []string
	for _, repo := range parseWorkspaceRepos(raw) {
		if fullName, ok := githubFullNameFromURL(repo.URL); ok {
			repos = append(repos, fullName)
		}
	}
	return repos
}

func workspaceHasGitHubOwner(repos []string, owner string) bool {
	for _, repo := range repos {
		if repoOwner, _, ok := splitGitHubFullName(repo); ok && strings.EqualFold(owner, repoOwner) {
			return true
		}
	}
	return false
}

func githubFullNameFromURL(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if strings.HasPrefix(value, "git@github.com:") {
		value = strings.TrimPrefix(value, "git@github.com:")
	} else {
		u, err := url.Parse(value)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
			return "", false
		}
		value = strings.TrimPrefix(u.Path, "/")
	}
	value = strings.TrimSuffix(value, ".git")
	owner, repo, ok := splitGitHubFullName(value)
	if !ok {
		return "", false
	}
	return owner + "/" + repo, true
}

func splitGitHubFullName(value string) (string, string, bool) {
	parts := strings.Split(strings.Trim(path.Clean(value), "/"), "/")
	if len(parts) != 2 || parts[0] == "." || parts[1] == "." {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// daemonGitHubTokenPermissionsAllowed admits only permissions from the
// read-only or push sets. GitHub interprets omitted permissions as absent, so
// any non-empty subset of the bounded set is safe to request.
func daemonGitHubTokenPermissionsAllowed(permissions map[string]string) bool {
	if len(permissions) == 0 {
		return false
	}
	pushSet := true
	readSet := true
	for name, level := range permissions {
		switch name {
		case "contents":
			pushSet = pushSet && level == "write"
			readSet = readSet && level == "read"
		case "pull_requests":
			pushSet = pushSet && level == "write"
			readSet = readSet && level == "read"
		case "issues", "checks", "actions":
			pushSet = false
			readSet = readSet && level == "read"
		case "metadata":
			pushSet = pushSet && level == "read"
			readSet = readSet && level == "read"
		default:
			return false
		}
	}
	return pushSet || readSet
}

// daemonGitHubTokenLaunchPathRouted accepts only a canonical repository checkout
// below the active task's work directory. The daemon token is trusted; this
// binding prevents one active task from asking for a token using another task's route.
func daemonGitHubTokenLaunchPathRouted(task db.AgentTaskQueue, launchPath string) bool {
	if task.Status != "running" || !task.RuntimeID.Valid || !task.WorkDir.Valid ||
		task.WorkDir.String == "" || launchPath == "" ||
		!filepath.IsAbs(task.WorkDir.String) || !filepath.IsAbs(launchPath) ||
		filepath.Clean(task.WorkDir.String) != task.WorkDir.String ||
		filepath.Clean(launchPath) != launchPath {
		return false
	}
	rel, err := filepath.Rel(task.WorkDir.String, launchPath)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// daemonSandboxAttestationValid accepts only a matching, fully sandboxed
// registration snapshot. Compare decoded values so harmless JSON whitespace
// or key ordering does not invalidate the per-request copy.
func daemonSandboxAttestationValid(storedRaw, requestRaw json.RawMessage) bool {
	decode := func(raw json.RawMessage) (map[string]any, bool) {
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, false
		}
		var value map[string]any
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			return nil, false
		}
		return value, true
	}
	stored, ok := decode(storedRaw)
	if !ok {
		return false
	}
	request, ok := decode(requestRaw)
	if !ok || !jsonValuesEqual(stored, request) {
		return false
	}
	if stored["mode"] != "on" || stored["isolated"] != true || stored["broker"] != "ready" {
		return false
	}
	paths, ok := stored["unsandboxed_paths"].([]any)
	return ok && len(paths) == 0
}

func jsonValuesEqual(left, right any) bool {
	a, err := json.Marshal(left)
	if err != nil {
		return false
	}
	b, err := json.Marshal(right)
	return err == nil && bytes.Equal(a, b)
}
