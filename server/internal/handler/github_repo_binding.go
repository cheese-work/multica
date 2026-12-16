package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12428: the GitHub repository ID of each workspace repository, resolved
// from the connected GitHub App installation(s) instead of a static per-host
// repo_ids map. The daemon broker reads the bindings through the daemon
// workspace repos route; a repository no installation covers stays unbound and
// the broker refuses it.

const (
	githubRepoListMaxPages = 200
	// githubRepoLazySyncInterval bounds how often a daemon read may trigger a
	// sync for a workspace that still has unbound repositories.
	githubRepoLazySyncInterval = time.Minute
	githubRepoLazySyncTimeout  = 30 * time.Second
)

// githubInstallationRepoLister returns every repository an installation can
// access. A Handler field of this type lets tests replace the GitHub call.
type githubInstallationRepoLister func(ctx context.Context, installationID int64) ([]GitHubRepositoryResponse, error)

func listAllGitHubInstallationRepositories(ctx context.Context, installationID int64) ([]GitHubRepositoryResponse, error) {
	const perPage = 100
	var all []GitHubRepositoryResponse
	for page := 1; page <= githubRepoListMaxPages; page++ {
		resp, err := fetchGitHubInstallationRepositories(ctx, installationID, page, perPage)
		if err != nil {
			return nil, err
		}
		all = append(all, resp.Repositories...)
		if resp.NextPage == nil {
			return all, nil
		}
	}
	return nil, errors.New("github installation lists too many repositories")
}

// githubRepoBindingSource is one installation and the repositories it covers.
type githubRepoBindingSource struct {
	InstallationID int64
	Repos          []GitHubRepositoryResponse
}

type githubRepoBinding struct {
	RepoID         int64
	InstallationID int64
}

// planGitHubRepoBindings picks, for each configured workspace repository
// (owner/repo, any case), the positive GitHub repository ID an installation
// reports for it. The first source that covers a repository wins. Keys of the
// result are lower-case owner/repo; an uncovered repository has no entry.
func planGitHubRepoBindings(configured []string, sources []githubRepoBindingSource) map[string]githubRepoBinding {
	want := make(map[string]struct{}, len(configured))
	for _, full := range configured {
		want[strings.ToLower(full)] = struct{}{}
	}
	out := make(map[string]githubRepoBinding)
	for _, src := range sources {
		for _, repo := range src.Repos {
			slug := strings.ToLower(strings.TrimSpace(repo.FullName))
			if _, ok := want[slug]; !ok || repo.ID <= 0 {
				continue
			}
			if _, bound := out[slug]; !bound {
				out[slug] = githubRepoBinding{RepoID: repo.ID, InstallationID: src.InstallationID}
			}
		}
	}
	return out
}

// syncWorkspaceGitHubRepoIDs refreshes the workspace's repository ID bindings
// from its allowed GitHub App installations. A binding survives only when an
// installation that answered still covers the repository: a repository GitHub
// no longer lists, and one whose installation could not be listed (so removal
// cannot be ruled out), is unbound and the broker fails closed for it. An
// unbound configured repository makes the next daemon read sync again, so a
// binding dropped by a failed listing returns by itself once GitHub answers.
// It returns how many installations could not be listed.
func (h *Handler) syncWorkspaceGitHubRepoIDs(ctx context.Context, workspaceID pgtype.UUID) (int, error) {
	ws, err := h.Queries.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return 0, fmt.Errorf("load workspace: %w", err)
	}
	configured := workspaceGitHubRepos(ws.Repos)
	installations, err := h.Queries.ListGitHubInstallationsByWorkspace(ctx, workspaceID)
	if err != nil {
		return 0, fmt.Errorf("list installations: %w", err)
	}
	lister := h.githubInstallationRepoLister
	if lister == nil {
		lister = listAllGitHubInstallationRepositories
	}
	var sources []githubRepoBindingSource
	failures := 0
	if len(configured) > 0 {
		for _, installation := range installations {
			if !workspaceHasGitHubOwner(configured, installation.AccountLogin) || !h.githubInstallationAllowed(installation) {
				continue
			}
			repos, lerr := lister(ctx, installation.InstallationID)
			if lerr != nil {
				failures++
				slog.WarnContext(ctx, "github: list installation repositories for repo-id sync failed",
					"installation_id", installation.InstallationID, "error", lerr)
				continue
			}
			sources = append(sources, githubRepoBindingSource{InstallationID: installation.InstallationID, Repos: repos})
		}
	}
	plan := planGitHubRepoBindings(configured, sources)
	slugs := make([]string, 0, len(plan))
	for slug := range plan {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		b := plan[slug]
		if err := h.Queries.UpsertWorkspaceGitHubRepo(ctx, db.UpsertWorkspaceGitHubRepoParams{
			WorkspaceID: workspaceID, Slug: slug, GithubRepoID: b.RepoID, InstallationID: b.InstallationID,
		}); err != nil {
			return failures, fmt.Errorf("save repository binding: %w", err)
		}
	}
	if err := h.Queries.DeleteWorkspaceGitHubReposNotIn(ctx, db.DeleteWorkspaceGitHubReposNotInParams{
		WorkspaceID: workspaceID, KeepSlugs: append([]string{}, slugs...),
	}); err != nil {
		return failures, fmt.Errorf("remove stale repository bindings: %w", err)
	}
	return failures, nil
}

// WorkspaceGitHubRepoBindingResponse is one workspace repository and whether
// its GitHub repository ID is bound.
type WorkspaceGitHubRepoBindingResponse struct {
	URL          string  `json:"url"`
	FullName     string  `json:"full_name"`
	GitHubRepoID *int64  `json:"github_repo_id"`
	Bound        bool    `json:"bound"`
	SyncedAt     *string `json:"synced_at"`
}

// WorkspaceGitHubRepoBindingsResponse is the body of the binding routes.
type WorkspaceGitHubRepoBindingsResponse struct {
	Repositories   []WorkspaceGitHubRepoBindingResponse `json:"repositories"`
	BoundCount     int                                  `json:"bound_count"`
	UnboundCount   int                                  `json:"unbound_count"`
	CanManage      bool                                 `json:"can_manage"`
	SyncConfigured bool                                 `json:"sync_configured"`
	// SyncErrors counts installations the last sync could not list.
	SyncErrors int `json:"sync_errors,omitempty"`
}

func buildGitHubRepoBindingViews(workspaceRepos []byte, rows []db.WorkspaceGithubRepo) []WorkspaceGitHubRepoBindingResponse {
	bySlug := make(map[string]db.WorkspaceGithubRepo, len(rows))
	for _, row := range rows {
		bySlug[row.Slug] = row
	}
	out := []WorkspaceGitHubRepoBindingResponse{}
	for _, repo := range parseWorkspaceRepos(workspaceRepos) {
		full, ok := githubFullNameFromURL(repo.URL)
		if !ok {
			continue
		}
		view := WorkspaceGitHubRepoBindingResponse{URL: repo.URL, FullName: full}
		if row, found := bySlug[strings.ToLower(full)]; found && row.GithubRepoID > 0 {
			id := row.GithubRepoID
			view.GitHubRepoID, view.Bound = &id, true
			view.SyncedAt = timestampToPtr(row.SyncedAt)
		}
		out = append(out, view)
	}
	return out
}

func (h *Handler) workspaceGitHubRepoBindings(ctx context.Context, workspaceID pgtype.UUID, canManage bool, syncErrors int) (WorkspaceGitHubRepoBindingsResponse, error) {
	ws, err := h.Queries.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return WorkspaceGitHubRepoBindingsResponse{}, err
	}
	rows, err := h.Queries.ListWorkspaceGitHubRepos(ctx, workspaceID)
	if err != nil {
		return WorkspaceGitHubRepoBindingsResponse{}, err
	}
	resp := WorkspaceGitHubRepoBindingsResponse{
		Repositories:   buildGitHubRepoBindingViews(ws.Repos, rows),
		CanManage:      canManage,
		SyncConfigured: isGitHubRepositoryBrowseConfigured(),
		SyncErrors:     syncErrors,
	}
	for _, repo := range resp.Repositories {
		if repo.Bound {
			resp.BoundCount++
		} else {
			resp.UnboundCount++
		}
	}
	return resp, nil
}

// ListWorkspaceGitHubRepoBindings reports, for each GitHub repository of the
// workspace, whether its GitHub repository ID is bound.
func (h *Handler) ListWorkspaceGitHubRepoBindings(w http.ResponseWriter, r *http.Request) {
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceIDFromURL(r, "id"), "workspace id")
	if !ok {
		return
	}
	member, _ := middleware.MemberFromContext(r.Context())
	resp, err := h.workspaceGitHubRepoBindings(r.Context(), wsUUID, roleAllowed(member.Role, "owner", "admin"), 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list repository bindings")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// SyncWorkspaceGitHubRepoBindings refreshes the workspace's repository ID
// bindings from its GitHub App installation(s). Owner or admin only.
func (h *Handler) SyncWorkspaceGitHubRepoBindings(w http.ResponseWriter, r *http.Request) {
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceIDFromURL(r, "id"), "workspace id")
	if !ok {
		return
	}
	if h.githubInstallationRepoLister == nil && !isGitHubRepositoryBrowseConfigured() {
		writeFeatureDisabled(w, "github_repository_browsing_not_configured", "github repository browsing is not configured")
		return
	}
	failures, err := h.syncWorkspaceGitHubRepoIDs(r.Context(), wsUUID)
	if err != nil {
		slog.WarnContext(r.Context(), "github: repository binding sync failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to sync repository bindings")
		return
	}
	githubRepoSyncThrottle.Store(uuidToString(wsUUID), time.Now())
	member, _ := middleware.MemberFromContext(r.Context())
	resp, err := h.workspaceGitHubRepoBindings(r.Context(), wsUUID, roleAllowed(member.Role, "owner", "admin"), failures)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list repository bindings")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// refreshGitHubRepoBindings re-syncs one workspace's bindings after its GitHub
// App installation changed (connect, update, removal or a repository change).
// It runs on a context detached from the request, never fails the caller, and
// does nothing when GitHub repository access is not configured. A failed sync
// drops the bindings it could not confirm; the lazy daemon-read sync rebinds them later.
func (h *Handler) refreshGitHubRepoBindings(ctx context.Context, workspaceID pgtype.UUID) {
	if h.githubInstallationRepoLister == nil && !isGitHubRepositoryBrowseConfigured() {
		return
	}
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubRepoLazySyncTimeout)
	defer cancel()
	if _, err := h.syncWorkspaceGitHubRepoIDs(syncCtx, workspaceID); err != nil {
		slog.WarnContext(ctx, "github: repository binding refresh failed", "workspace_id", uuidToString(workspaceID), "error", err)
		return
	}
	githubRepoSyncThrottle.Store(uuidToString(workspaceID), time.Now())
}

// refreshGitHubRepoBindingsForInstallation refreshes every workspace bound to
// the installation.
func (h *Handler) refreshGitHubRepoBindingsForInstallation(ctx context.Context, installationID int64) {
	rows, err := h.Queries.ListGitHubInstallationsByInstallationID(ctx, installationID)
	if err != nil {
		slog.WarnContext(ctx, "github: list installation bindings for repo-id refresh failed", "installation_id", installationID, "error", err)
		return
	}
	for _, row := range rows {
		h.refreshGitHubRepoBindings(ctx, row.WorkspaceID)
	}
}

var githubRepoSyncThrottle sync.Map // workspace UUID string -> time.Time of the last attempt

// githubRepoIDsForDaemon returns the workspace's lower-case owner/repo to
// GitHub repository ID map for the daemon broker. When a configured GitHub
// repository is still unbound it first tries one sync, at most once per
// interval per workspace, so a newly added repository works without a manual
// sync. A failed sync leaves the stored bindings; the broker fails closed for anything unbound.
func (h *Handler) githubRepoIDsForDaemon(ctx context.Context, workspaceID pgtype.UUID, workspaceRepos []byte) map[string]int64 {
	load := func() (map[string]int64, bool) {
		rows, err := h.Queries.ListWorkspaceGitHubRepos(ctx, workspaceID)
		if err != nil {
			slog.WarnContext(ctx, "github: load repository bindings failed", "error", err)
			return nil, false
		}
		ids := make(map[string]int64, len(rows))
		for _, row := range rows {
			if row.GithubRepoID > 0 {
				ids[row.Slug] = row.GithubRepoID
			}
		}
		return ids, true
	}
	ids, ok := load()
	if !ok {
		return nil
	}
	unbound := false
	for _, full := range workspaceGitHubRepos(workspaceRepos) {
		if ids[strings.ToLower(full)] <= 0 {
			unbound = true
			break
		}
	}
	if !unbound || (h.githubInstallationRepoLister == nil && !isGitHubRepositoryBrowseConfigured()) {
		return ids
	}
	key := uuidToString(workspaceID)
	if last, seen := githubRepoSyncThrottle.Load(key); seen {
		if at, isTime := last.(time.Time); !isTime || time.Since(at) < githubRepoLazySyncInterval {
			return ids
		}
	}
	githubRepoSyncThrottle.Store(key, time.Now())
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubRepoLazySyncTimeout)
	defer cancel()
	if _, err := h.syncWorkspaceGitHubRepoIDs(syncCtx, workspaceID); err != nil {
		slog.WarnContext(ctx, "github: lazy repository binding sync failed", "error", err)
		return ids
	}
	if refreshed, ok := load(); ok {
		return refreshed
	}
	return ids
}
