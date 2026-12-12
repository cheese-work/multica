package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestPlanGitHubRepoBindings(t *testing.T) {
	sources := []githubRepoBindingSource{
		{InstallationID: 1, Repos: []GitHubRepositoryResponse{
			{ID: 101, FullName: "Acme/Widgets"},
			{ID: 102, FullName: "acme/not-in-workspace"},
			{ID: 0, FullName: "acme/zero-id"},
		}},
		{InstallationID: 2, Repos: []GitHubRepositoryResponse{
			{ID: 999, FullName: "acme/widgets"}, // first installation wins
			{ID: 201, FullName: "other/gadgets"},
		}},
	}
	got := planGitHubRepoBindings([]string{"acme/widgets", "other/Gadgets", "acme/zero-id", "acme/uncovered"}, sources)

	want := map[string]githubRepoBinding{
		"acme/widgets":  {RepoID: 101, InstallationID: 1},
		"other/gadgets": {RepoID: 201, InstallationID: 2},
	}
	if len(got) != len(want) {
		t.Fatalf("bindings = %v, want %v", got, want)
	}
	for slug, b := range want {
		if got[slug] != b {
			t.Fatalf("bindings = %v, want %v", got, want)
		}
	}
}

func TestBuildGitHubRepoBindingViewsMarksBoundAndUnbound(t *testing.T) {
	raw := []byte(`[{"url":"https://github.com/Acme/Widgets.git"},{"url":"https://github.com/acme/new.git"},{"url":"git@example.com:team/api.git"}]`)
	views := buildGitHubRepoBindingViews(raw, []db.WorkspaceGithubRepo{{Slug: "acme/widgets", GithubRepoID: 101}})

	if len(views) != 2 {
		t.Fatalf("views = %+v, want only the two GitHub repositories", views)
	}
	if !views[0].Bound || views[0].GitHubRepoID == nil || *views[0].GitHubRepoID != 101 || views[0].FullName != "Acme/Widgets" {
		t.Fatalf("first view = %+v, want bound to 101", views[0])
	}
	if views[1].Bound || views[1].GitHubRepoID != nil {
		t.Fatalf("second view = %+v, want unbound", views[1])
	}
}

// bindingTestHandler is the shared test handler with a fake installation
// repository listing.
func bindingTestHandler(lister githubInstallationRepoLister) *Handler {
	h := *testHandler
	h.githubInstallationRepoLister = lister
	return &h
}

func cleanWorkspaceGitHubRepos(t *testing.T) {
	t.Helper()
	del := func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM workspace_github_repo WHERE workspace_id = $1`, testWorkspaceID)
	}
	del()
	t.Cleanup(del)
	githubRepoSyncThrottle.Delete(testWorkspaceID)
}

func TestSyncWorkspaceGitHubRepoBindingsPopulatesIDsFromInstallation(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	cleanWorkspaceGitHubRepos(t)
	const installationID = int64(122428001)
	seedAllowlistRow(t, installationID, "acme", nil)
	setHandlerTestWorkspaceRepos(t, []map[string]string{
		{"url": "https://github.com/acme/widgets.git"},
		{"url": "https://github.com/acme/gadgets.git"},
		{"url": "https://github.com/acme/uncovered.git"},
	})
	h := bindingTestHandler(func(_ context.Context, id int64) ([]GitHubRepositoryResponse, error) {
		if id != installationID {
			return nil, nil
		}
		return []GitHubRepositoryResponse{{ID: 501, FullName: "acme/widgets"}, {ID: 502, FullName: "acme/gadgets"}}, nil
	})

	req := withURLParam(newRequest("POST", "/api/workspaces/"+testWorkspaceID+"/github/repo-bindings/sync", nil), "id", testWorkspaceID)
	var resp WorkspaceGitHubRepoBindingsResponse
	testutil.Call(t, h.SyncWorkspaceGitHubRepoBindings, req).Want(http.StatusOK).JSON(&resp)

	if resp.BoundCount != 2 || resp.UnboundCount != 1 || len(resp.Repositories) != 3 {
		t.Fatalf("response = %+v, want 2 bound and 1 unbound", resp)
	}
	rows, err := h.Queries.ListWorkspaceGitHubRepos(context.Background(), parseUUID(testWorkspaceID))
	if err != nil || len(rows) != 2 || rows[0].Slug != "acme/gadgets" || rows[0].GithubRepoID != 502 || rows[1].GithubRepoID != 501 {
		t.Fatalf("stored bindings = %+v, %v", rows, err)
	}
}

// A failed listing cannot rule out that a repository left the installation, so
// its binding is dropped (the broker fails closed) and the next daemon read
// rebinds it once GitHub answers, with no manual sync.
func TestFailedInstallationListingUnbindsThenDaemonReadRebinds(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	cleanWorkspaceGitHubRepos(t)
	const installationID = int64(122428002)
	seedAllowlistRow(t, installationID, "acme", nil)
	seedWidgetsBinding(t, installationID)
	ctx := context.Background()
	githubUp := false
	h := bindingTestHandler(func(context.Context, int64) ([]GitHubRepositoryResponse, error) {
		if !githubUp {
			return nil, errors.New("github unavailable")
		}
		return []GitHubRepositoryResponse{{ID: 501, FullName: "acme/widgets"}}, nil
	})

	failures, err := h.syncWorkspaceGitHubRepoIDs(ctx, parseUUID(testWorkspaceID))
	if err != nil || failures != 1 {
		t.Fatalf("sync = (%d, %v), want one failed installation and no error", failures, err)
	}
	if n := storedBindingCount(t); n != 0 {
		t.Fatalf("bindings after a failed listing = %d, want 0 (cannot confirm the repository is still covered)", n)
	}

	githubUp = true
	req := newDaemonTokenRequest("GET", "/api/daemon/workspaces/"+testWorkspaceID+"/repos", nil, testWorkspaceID, "test-daemon-mdt")
	req = withURLParam(req, "workspaceId", testWorkspaceID)
	var resp struct {
		GitHubRepoIDs map[string]int64 `json:"github_repo_ids"`
	}
	testutil.Call(t, h.GetDaemonWorkspaceRepos, req).Want(http.StatusOK).JSON(&resp)
	if resp.GitHubRepoIDs["acme/widgets"] != 501 {
		t.Fatalf("github_repo_ids after recovery = %v, want acme/widgets bound to 501 without a manual sync", resp.GitHubRepoIDs)
	}
	if n := storedBindingCount(t); n != 1 {
		t.Fatalf("stored bindings after recovery = %d, want 1", n)
	}
}

func TestGetDaemonWorkspaceReposCarriesGitHubRepoIDsAndSyncsUnboundRepos(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	cleanWorkspaceGitHubRepos(t)
	const installationID = int64(122428003)
	seedAllowlistRow(t, installationID, "acme", nil)
	setHandlerTestWorkspaceRepos(t, []map[string]string{
		{"url": "https://github.com/acme/widgets.git"},
		{"url": "https://github.com/acme/uncovered.git"},
	})
	h := bindingTestHandler(func(context.Context, int64) ([]GitHubRepositoryResponse, error) {
		return []GitHubRepositoryResponse{{ID: 501, FullName: "Acme/Widgets"}}, nil
	})

	req := newDaemonTokenRequest("GET", "/api/daemon/workspaces/"+testWorkspaceID+"/repos", nil, testWorkspaceID, "test-daemon-mdt")
	req = withURLParam(req, "workspaceId", testWorkspaceID)
	var resp struct {
		GitHubRepoIDs map[string]int64 `json:"github_repo_ids"`
	}
	testutil.Call(t, h.GetDaemonWorkspaceRepos, req).Want(http.StatusOK).JSON(&resp)

	if len(resp.GitHubRepoIDs) != 1 || resp.GitHubRepoIDs["acme/widgets"] != 501 {
		t.Fatalf("github_repo_ids = %v, want only the covered repository (uncovered stays absent, so the broker fails closed)", resp.GitHubRepoIDs)
	}
}

func seedWidgetsBinding(t *testing.T, installationID int64) {
	t.Helper()
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/acme/widgets.git"}})
	if err := testHandler.Queries.UpsertWorkspaceGitHubRepo(context.Background(), db.UpsertWorkspaceGitHubRepoParams{
		WorkspaceID: parseUUID(testWorkspaceID), Slug: "acme/widgets", GithubRepoID: 501, InstallationID: installationID,
	}); err != nil {
		t.Fatal(err)
	}
}

func storedBindingCount(t *testing.T) int {
	t.Helper()
	rows, err := testHandler.Queries.ListWorkspaceGitHubRepos(context.Background(), parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// CHE-12428 lifecycle: removing the installation unbinds its repositories with
// no manual sync, even when GitHub cannot be listed for the rest.
func TestInstallationDeletedWebhookUnbindsRepositories(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	cleanWorkspaceGitHubRepos(t)
	const installationID = int64(122428011)
	seedAllowlistRow(t, installationID, "acme", nil)
	seedWidgetsBinding(t, installationID)
	h := bindingTestHandler(func(context.Context, int64) ([]GitHubRepositoryResponse, error) {
		return nil, errors.New("github unavailable")
	})

	body, _ := json.Marshal(map[string]any{
		"action":       "deleted",
		"installation": map[string]any{"id": installationID, "account": map[string]any{"id": 1, "login": "acme", "type": "Organization"}},
	})
	h.handleInstallationEvent(context.Background(), body)

	if n := storedBindingCount(t); n != 0 {
		t.Fatalf("bindings after the installation was deleted = %d, want 0", n)
	}
}

func TestDeleteGitHubInstallationUnbindsRepositories(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	cleanWorkspaceGitHubRepos(t)
	const installationID = int64(122428012)
	row := seedAllowlistRow(t, installationID, "acme", nil)
	seedWidgetsBinding(t, installationID)
	h := bindingTestHandler(func(context.Context, int64) ([]GitHubRepositoryResponse, error) { return nil, nil })

	req := withURLParams(newRequest("DELETE", "/api/workspaces/"+testWorkspaceID+"/github/installations/"+uuidToString(row.ID), nil),
		"id", testWorkspaceID, "installationId", uuidToString(row.ID))
	testutil.Call(t, h.DeleteGitHubInstallation, req).Want(http.StatusNoContent)

	if n := storedBindingCount(t); n != 0 {
		t.Fatalf("bindings after the installation was removed = %d, want 0", n)
	}
}

// Repositories added to an installation bind from the signed event, and a
// reconnected installation (setup update, permissions accepted) rebinds too.
func TestInstallationLifecycleEventsRebindRepositories(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	cases := map[string]struct {
		event string
		body  map[string]any
	}{
		"installation_repositories": {"installation_repositories", map[string]any{"action": "added"}},
		"new_permissions_accepted":  {"installation", map[string]any{"action": "new_permissions_accepted"}},
	}
	installationIDs := map[string]int64{"installation_repositories": 122428013, "new_permissions_accepted": 122428014}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cleanWorkspaceGitHubRepos(t)
			installationID := installationIDs[name]
			seedAllowlistRow(t, installationID, "acme", nil)
			setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/acme/widgets.git"}})
			h := bindingTestHandler(func(context.Context, int64) ([]GitHubRepositoryResponse, error) {
				return []GitHubRepositoryResponse{{ID: 501, FullName: "acme/widgets"}}, nil
			})
			tc.body["installation"] = map[string]any{"id": installationID, "account": map[string]any{"id": 1, "login": "acme", "type": "Organization"}}
			body, _ := json.Marshal(tc.body)
			if tc.event == "installation" {
				h.handleInstallationEvent(context.Background(), body)
			} else {
				h.handleInstallationRepositoriesEvent(context.Background(), body)
			}
			rows, err := h.Queries.ListWorkspaceGitHubRepos(context.Background(), parseUUID(testWorkspaceID))
			if err != nil || len(rows) != 1 || rows[0].GithubRepoID != 501 || rows[0].InstallationID != installationID {
				t.Fatalf("bindings after %s = %+v, %v; want acme/widgets bound to 501", name, rows, err)
			}
		})
	}
}

// Connecting an installation through the setup callback binds the workspace's
// repositories with no manual sync.
func TestSetupCallbackBindsRepositoryIDs(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	cleanWorkspaceGitHubRepos(t)
	const installationID = int64(122428021)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM github_installation WHERE installation_id = $1`, installationID)
	})
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/owner/widgets.git"}})
	withTestAllowlist(t, "")
	h := bindingTestHandler(func(_ context.Context, id int64) ([]GitHubRepositoryResponse, error) {
		if id != installationID {
			return nil, nil
		}
		return []GitHubRepositoryResponse{{ID: 501, FullName: "owner/widgets"}}, nil
	})

	loc := callSetup(t, h, bindFixture(t, installationID, 9001, true))
	if !strings.Contains(loc, "github_connected=1") {
		t.Fatalf("redirect = %q, want success", loc)
	}
	rows, err := h.Queries.ListWorkspaceGitHubRepos(ctx, parseUUID(testWorkspaceID))
	if err != nil || len(rows) != 1 || rows[0].Slug != "owner/widgets" || rows[0].GithubRepoID != 501 || rows[0].InstallationID != installationID {
		t.Fatalf("bindings after the setup callback = %+v, %v; want owner/widgets bound to 501", rows, err)
	}
}
