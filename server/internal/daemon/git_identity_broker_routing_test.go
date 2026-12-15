package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// CHE-12616 (supersedes the CHE-12509 D3 refusal): upstream Managed Bot Git
// identity ("bot" mode) keeps its attribution (bot author/committer, triggerer
// co-author trailer, no signing) when the fork's push broker is configured,
// but the agent never receives a raw GitHub App contents:write token. Pushes
// and PR writes go through the broker; the daemon wires no credential helper,
// no HTTPS pushurl rewrite and no GH_TOKEN.

func newBrokerRefusalTestDaemon(t *testing.T, serverURL string, broker bool) *Daemon {
	t.Helper()
	d := newTestDaemonForHealth(t, serverURL)
	if broker {
		d.cfg.Broker = &BrokerConfig{AppID: "1", InstallationID: 2, RepoIDs: map[string]int64{"acme/demo": 42}}
	}
	d.workspaces["ws-1"] = newWorkspaceState("ws-1", nil, "v1", []RepoData{{URL: "https://github.com/acme/demo"}}, json.RawMessage(`{"agent_git_identity_mode":"bot"}`))
	return d
}

// tokenCountingServer fails the test when a raw Bot token is requested while
// the broker refuses bot mode, and otherwise answers as a managed App.
func tokenCountingServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/daemon/workspaces/ws-1/repos" {
			_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
				WorkspaceID:  "ws-1",
				Repos:        []RepoData{{URL: "https://github.com/acme/demo"}},
				ReposVersion: "v1",
				Settings:     json.RawMessage(`{"agent_git_identity_mode":"bot"}`),
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/github/repo-token") {
			calls.Add(1)
		}
		_ = json.NewEncoder(w).Encode(GitHubRepoTokenResponse{
			Managed:  true,
			Token:    "ghs_raw_contents_write",
			BotLogin: "multica[bot]",
			BotEmail: "1+multica[bot]@users.noreply.github.com",
			Owner:    "acme",
			Repo:     "demo",
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBotGitIdentityModeKeptWhenBrokerConfigured(t *testing.T) {
	var calls atomic.Int32
	srv := tokenCountingServer(t, &calls)

	withBroker := newBrokerRefusalTestDaemon(t, srv.URL, true)
	if !withBroker.botGitIdentityBrokerRouted() {
		t.Fatal("a configured broker must route bot mode through the broker")
	}
	if got := withBroker.workspaceAgentGitIdentityMode("ws-1"); got != "bot" {
		t.Fatalf("workspace bot mode with broker = %q, want bot", got)
	}
	// Even a claim that says bot and a workspace without cached settings must
	// not mint a raw token into the agent environment.
	delete(withBroker.workspaces, "ws-1")
	task := Task{WorkspaceID: "ws-1", AgentGitIdentityMode: "bot", Repos: []RepoData{{URL: "https://github.com/acme/demo"}}}
	if token, botMode := withBroker.resolveTaskManagedGitHubToken(context.Background(), task); token != "" || botMode {
		t.Fatalf("resolveTaskManagedGitHubToken with broker = (%q, %v), want (\"\", false)", token, botMode)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("raw Bot token requested %d times while the broker owns credentials", n)
	}

	// Without a broker, upstream bot mode keeps working.
	without := newBrokerRefusalTestDaemon(t, srv.URL, false)
	if without.botGitIdentityBrokerRouted() {
		t.Fatal("no broker configured must not broker-route bot mode")
	}
	if got := without.workspaceAgentGitIdentityMode("ws-1"); got != "bot" {
		t.Fatalf("workspace bot mode without broker = %q, want bot", got)
	}
}

func TestGitCredentialHandlerRefusedWhenBrokerConfigured(t *testing.T) {
	var calls atomic.Int32
	srv := tokenCountingServer(t, &calls)
	d := newBrokerRefusalTestDaemon(t, srv.URL, true)
	d.registerActiveRepoCheckoutTask("mat_task", activeRepoCheckoutTask{
		WorkspaceID:          "ws-1",
		TaskID:               "task-1",
		AgentName:            "Emacs",
		WorkDir:              t.TempDir(),
		AgentGitIdentityMode: "bot",
	})

	req := httptest.NewRequest(http.MethodPost, "/repo/git-credential", strings.NewReader("protocol=https\nhost=github.com\npath=acme/demo.git\n\n"))
	req.Header.Set("Authorization", "Bearer mat_task")
	rec := httptest.NewRecorder()
	d.gitCredentialHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ghs_raw_contents_write") {
		t.Fatalf("raw token leaked: %q", rec.Body.String())
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("raw Bot token requested %d times", n)
	}

	// Unauthenticated callers still get the auth error, not the refusal.
	reqNoAuth := httptest.NewRequest(http.MethodPost, "/repo/git-credential", strings.NewReader("host=github.com\npath=acme/demo.git\n"))
	recNoAuth := httptest.NewRecorder()
	d.gitCredentialHandler().ServeHTTP(recNoAuth, reqNoAuth)
	if recNoAuth.Code == http.StatusOK || recNoAuth.Code == http.StatusForbidden {
		t.Fatalf("unauthenticated status = %d", recNoAuth.Code)
	}
}

func postBotCheckout(t *testing.T, d *Daemon, task activeRepoCheckoutTask) *httptest.ResponseRecorder {
	t.Helper()
	d.registerActiveRepoCheckoutTask("mat_bot_mode", task)
	payload, _ := json.Marshal(repoCheckoutRequest{
		URL:         "https://github.com/acme/demo",
		WorkspaceID: "ws-1",
		TaskID:      "task-1",
		WorkDir:     task.WorkDir,
		AgentName:   task.AgentName,
	})
	req := httptest.NewRequest(http.MethodPost, "/repo/checkout", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer mat_bot_mode")
	rec := httptest.NewRecorder()
	d.repoCheckoutHandler().ServeHTTP(rec, req)
	return rec
}

func TestRepoCheckoutHandlerBrokerRoutedBotIdentity(t *testing.T) {
	var calls atomic.Int32
	srv := tokenCountingServer(t, &calls)
	cache := &recordingRepoCache{lookupPath: t.TempDir()}
	d := newBrokerRefusalTestDaemon(t, srv.URL, true)
	d.repoCache = cache
	workDir := t.TempDir()
	rec := postBotCheckout(t, d, activeRepoCheckoutTask{
		WorkspaceID:          "ws-1",
		TaskID:               "task-1",
		AgentName:            "Emacs",
		WorkDir:              workDir,
		RuntimeOwnerID:       "owner-1",
		InitiatorID:          "other-user-2",
		InitiatorGitName:     "Ada Lovelace",
		InitiatorGitEmail:    "ada@example.com",
		AgentGitIdentityMode: "bot",
		GitHubBotName:        "acme-app[bot]",
		GitHubBotEmail:       "7+acme-app[bot]@users.noreply.github.com",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if len(cache.params) != 1 {
		t.Fatalf("expected 1 worktree call, got %d", len(cache.params))
	}
	gid := cache.params[0].GitIdentity
	if gid == nil {
		t.Fatal("broker-routed bot mode must keep the Managed Bot commit identity")
	}
	// Attribution is preserved.
	if gid.AuthorName != "Emacs (Multica)" || gid.AuthorEmail != "7+acme-app[bot]@users.noreply.github.com" {
		t.Fatalf("author = %q <%s>", gid.AuthorName, gid.AuthorEmail)
	}
	if gid.CommitterName != "acme-app[bot]" || gid.CommitterEmail != "7+acme-app[bot]@users.noreply.github.com" {
		t.Fatalf("committer = %q <%s>", gid.CommitterName, gid.CommitterEmail)
	}
	if gid.CoAuthorTrailer != "Co-authored-by: Ada Lovelace <ada@example.com>" {
		t.Fatalf("co-author trailer = %q", gid.CoAuthorTrailer)
	}
	if !gid.DisableSigning {
		t.Fatal("bot commits cannot be signed with the host key")
	}
	// No raw credential path: no helper, no HTTPS pushurl rewrite, no token mint.
	if gid.CredentialHelperURL != "" || gid.RemoteHTTPSURL != "" {
		t.Fatalf("broker-routed identity wired a credential path: %+v", gid)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("raw Bot token requested %d times", n)
	}
}

func TestRepoCheckoutHandlerBrokerRoutedBotBlocksCrossUserUnconnectedRepo(t *testing.T) {
	var calls atomic.Int32
	srv := tokenCountingServer(t, &calls)
	cache := &recordingRepoCache{lookupPath: t.TempDir()}
	d := newBrokerRefusalTestDaemon(t, srv.URL, true)
	d.cfg.Broker.RepoIDs = map[string]int64{"acme/other": 7} // acme/demo is not broker-connected
	d.repoCache = cache
	workDir := t.TempDir()
	rec := postBotCheckout(t, d, activeRepoCheckoutTask{
		WorkspaceID:          "ws-1",
		TaskID:               "task-1",
		AgentName:            "Emacs",
		WorkDir:              workDir,
		RuntimeOwnerID:       "owner-1",
		InitiatorID:          "other-user-2",
		AgentGitIdentityMode: "bot",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", rec.Code, rec.Body.String())
	}
	if len(cache.params) != 0 {
		t.Fatalf("worktree created for blocked checkout: %d", len(cache.params))
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("raw Bot token requested %d times", n)
	}
}

// serverRepoIDsOnlyServer maps acme/demo solely in the server's workspace
// repo-ID map (token_source "server"), never in the host's local repo_ids, and
// fails the test if a raw Bot token is requested.
func serverRepoIDsOnlyServer(t *testing.T, tokenCalls *atomic.Int32, ids map[string]int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/daemon/workspaces/ws-1/repos":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workspace_id":    "ws-1",
				"repos":           []RepoData{{URL: "https://github.com/acme/demo"}},
				"repos_version":   "v1",
				"settings":        json.RawMessage(`{"agent_git_identity_mode":"bot"}`),
				"github_repo_ids": ids,
			})
		case strings.HasSuffix(r.URL.Path, "/github/repo-token"):
			tokenCalls.Add(1)
			http.Error(w, "raw token must not be requested", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// CHE-12616 review round 1: a repository known only to the server's repo-ID
// map must keep bot attribution at checkout, including for another user's
// task, while still getting no credential helper and no raw token.
func TestRepoCheckoutHandlerBrokerRoutedBotUsesServerOnlyRepoIDs(t *testing.T) {
	var calls atomic.Int32
	srv := serverRepoIDsOnlyServer(t, &calls, map[string]int64{"acme/demo": 42})
	cache := &recordingRepoCache{lookupPath: t.TempDir()}
	d := newBrokerRefusalTestDaemon(t, srv.URL, true)
	d.cfg.Broker = &BrokerConfig{AppID: "1", InstallationID: 2, TokenSource: "server", RepoIDs: map[string]int64{"acme/other": 7}}
	d.repoCache = cache
	rec := postBotCheckout(t, d, activeRepoCheckoutTask{
		WorkspaceID:          "ws-1",
		TaskID:               "task-1",
		AgentName:            "Emacs",
		WorkDir:              t.TempDir(),
		RuntimeOwnerID:       "owner-1",
		InitiatorID:          "other-user-2",
		InitiatorGitName:     "Ada Lovelace",
		InitiatorGitEmail:    "ada@example.com",
		AgentGitIdentityMode: "bot",
		GitHubBotName:        "acme-app[bot]",
		GitHubBotEmail:       "7+acme-app[bot]@users.noreply.github.com",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a server-mapped repo; body = %s", rec.Code, rec.Body.String())
	}
	if len(cache.params) != 1 {
		t.Fatalf("expected 1 worktree call, got %d", len(cache.params))
	}
	gid := cache.params[0].GitIdentity
	if gid == nil {
		t.Fatal("server-mapped repo lost bot attribution")
	}
	if gid.AuthorName != "Emacs (Multica)" || gid.CommitterName != "acme-app[bot]" ||
		gid.CommitterEmail != "7+acme-app[bot]@users.noreply.github.com" {
		t.Fatalf("identity = %+v", gid)
	}
	if gid.CoAuthorTrailer != "Co-authored-by: Ada Lovelace <ada@example.com>" {
		t.Fatalf("co-author trailer = %q", gid.CoAuthorTrailer)
	}
	if !gid.DisableSigning {
		t.Fatal("bot commits cannot be signed with the host key")
	}
	if gid.CredentialHelperURL != "" || gid.RemoteHTTPSURL != "" || gid.GitHubOwner != "" || gid.GitHubRepo != "" {
		t.Fatalf("broker-routed identity wired a credential path: %+v", gid)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("raw Bot token requested %d times", n)
	}
}

// A repo in neither the local nor the server map still fails closed for
// another user's task.
func TestRepoCheckoutHandlerBrokerRoutedBotServerMapStillBlocksUnknownRepo(t *testing.T) {
	var calls atomic.Int32
	srv := serverRepoIDsOnlyServer(t, &calls, map[string]int64{"acme/else": 9})
	cache := &recordingRepoCache{lookupPath: t.TempDir()}
	d := newBrokerRefusalTestDaemon(t, srv.URL, true)
	d.cfg.Broker = &BrokerConfig{AppID: "1", InstallationID: 2, TokenSource: "server", RepoIDs: map[string]int64{"acme/other": 7}}
	d.repoCache = cache
	rec := postBotCheckout(t, d, activeRepoCheckoutTask{
		WorkspaceID:          "ws-1",
		TaskID:               "task-1",
		AgentName:            "Emacs",
		WorkDir:              t.TempDir(),
		RuntimeOwnerID:       "owner-1",
		InitiatorID:          "other-user-2",
		AgentGitIdentityMode: "bot",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", rec.Code, rec.Body.String())
	}
	if len(cache.params) != 0 {
		t.Fatalf("worktree created for blocked checkout: %d", len(cache.params))
	}
}

// CHE-12616 review round 2: a run whose broker already resolved the repo ID at
// launch stays authoritative at checkout. The workspace lookup lists the repo
// without an ID (or would fail), yet another user's task keeps bot attribution
// from the run's own map, with no raw token or credential helper.
func TestRepoCheckoutHandlerBrokerRoutedBotPrefersRunBrokerRepoIDs(t *testing.T) {
	var calls atomic.Int32
	srv := serverRepoIDsOnlyServer(t, &calls, map[string]int64{})
	cache := &recordingRepoCache{lookupPath: t.TempDir()}
	d := newBrokerRefusalTestDaemon(t, srv.URL, true)
	d.cfg.Broker = &BrokerConfig{AppID: "1", InstallationID: 2, TokenSource: "server", RepoIDs: map[string]int64{"acme/other": 7}}
	d.repoCache = cache
	rec := postBotCheckout(t, d, activeRepoCheckoutTask{
		WorkspaceID:          "ws-1",
		TaskID:               "task-1",
		AgentName:            "Emacs",
		WorkDir:              t.TempDir(),
		RuntimeOwnerID:       "owner-1",
		InitiatorID:          "other-user-2",
		InitiatorGitName:     "Ada Lovelace",
		InitiatorGitEmail:    "ada@example.com",
		AgentGitIdentityMode: "bot",
		GitHubBotName:        "acme-app[bot]",
		GitHubBotEmail:       "7+acme-app[bot]@users.noreply.github.com",
		Broker:               &runBroker{cfg: &BrokerConfig{RepoIDs: map[string]int64{"acme/demo": 42}}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the run broker's map; body = %s", rec.Code, rec.Body.String())
	}
	if len(cache.params) != 1 {
		t.Fatalf("expected 1 worktree call, got %d", len(cache.params))
	}
	gid := cache.params[0].GitIdentity
	if gid == nil {
		t.Fatal("run-broker-known repo lost bot attribution")
	}
	if gid.CommitterName != "acme-app[bot]" || gid.CoAuthorTrailer != "Co-authored-by: Ada Lovelace <ada@example.com>" || !gid.DisableSigning {
		t.Fatalf("identity = %+v", gid)
	}
	if gid.CredentialHelperURL != "" || gid.RemoteHTTPSURL != "" {
		t.Fatalf("broker-routed identity wired a credential path: %+v", gid)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("raw Bot token requested %d times", n)
	}
}
