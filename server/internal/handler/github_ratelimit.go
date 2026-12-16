package handler

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// GitHubRateLimitInstallation is the live GitHub App quota of one workspace
// installation (CHE-12230). Observed is false until the server has made a
// GitHub call for it since the last restart.
type GitHubRateLimitInstallation struct {
	InstallationID *int64     `json:"installation_id,omitempty"`
	AccountLogin   string     `json:"account_login"`
	Observed       bool       `json:"observed"`
	Remaining      int        `json:"remaining"`
	Limit          int        `json:"limit"`
	ResetAt        *time.Time `json:"reset_at"`
	Floor          int        `json:"floor"`
	Throttled      bool       `json:"throttled"`
	// GraphQL is the separate GraphQL bucket; nil until it has been observed.
	GraphQL *GitHubRateLimitBucket `json:"graphql,omitempty"`
}

// GitHubRateLimitBucket is one GraphQL quota window of an installation.
type GitHubRateLimitBucket struct {
	Remaining int       `json:"remaining"`
	Limit     int       `json:"limit"`
	ResetAt   time.Time `json:"reset_at"`
	Floor     int       `json:"floor"`
	Throttled bool      `json:"throttled"`
}

// GitHubRateLimitResponse is GET /api/github/rate-limit.
type GitHubRateLimitResponse struct {
	Configured    bool                          `json:"configured"`
	Installations []GitHubRateLimitInstallation `json:"installations"`
	// Callers counts the server's GitHub requests per API family since the
	// last restart. It is server-wide: the quota is shared by every workspace
	// on the App.
	Callers []ghsnapshot.CallerStat `json:"callers"`
}

// buildGitHubRateLimitResponse joins a workspace's installations with the
// client's observed quota. The numeric installation id is for managers only.
func buildGitHubRateLimitResponse(configured, canManage bool, installs []db.GithubInstallation, status ghsnapshot.QuotaStatus) GitHubRateLimitResponse {
	byID := make(map[int64]ghsnapshot.RateStatus, len(status.Installations))
	for _, s := range status.Installations {
		byID[s.InstallationID] = s
	}
	resp := GitHubRateLimitResponse{
		Configured:    configured,
		Installations: make([]GitHubRateLimitInstallation, 0, len(installs)),
		Callers:       status.Callers,
	}
	if resp.Callers == nil {
		resp.Callers = []ghsnapshot.CallerStat{}
	}
	for _, in := range installs {
		out := GitHubRateLimitInstallation{AccountLogin: in.AccountLogin}
		if canManage {
			id := in.InstallationID
			out.InstallationID = &id
		}
		if s, ok := byID[in.InstallationID]; ok {
			reset := s.ResetAt
			out.Observed, out.Remaining, out.Limit, out.ResetAt = true, s.Remaining, s.Limit, &reset
			out.Floor, out.Throttled = s.Floor, s.Throttled
			if g := s.GraphQL; g != nil {
				out.GraphQL = &GitHubRateLimitBucket{Remaining: g.Remaining, Limit: g.Limit, ResetAt: g.ResetAt, Floor: g.Floor, Throttled: g.Throttled}
			}
		}
		resp.Installations = append(resp.Installations, out)
	}
	return resp
}

// GetGitHubRateLimit (GET /api/github/rate-limit) shows the shared GitHub App
// quota so people and agents need no raw `gh api rate_limit`. Any member reads.
func (h *Handler) GetGitHubRateLimit(w http.ResponseWriter, r *http.Request) {
	wsID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, wsID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, wsID, "workspace not found")
	if !ok {
		return
	}
	installs, err := h.Queries.ListGitHubInstallationsByWorkspace(r.Context(), wsUUID)
	if err != nil {
		slog.Error("github rate limit: list installations", "workspace_id", wsID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read installations")
		return
	}
	var status ghsnapshot.QuotaStatus
	configured := false
	if h.PRRefresh != nil {
		configured = h.PRRefresh.Enabled()
		status = h.PRRefresh.Client().QuotaStatus()
	}
	writeJSON(w, http.StatusOK, buildGitHubRateLimitResponse(configured, roleAllowed(member.Role, "owner", "admin"), installs, status))
}
