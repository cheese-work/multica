package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// CHE-12619: the settings.commit_author_app opt-in is retired. A stored flag
// no longer changes the Git identity mode; the SQL migration moves flagged
// workspaces to agent_git_identity_mode=bot, and only that setting is read.

const migratedSettings = `{"commit_author_app":true,"agent_git_identity_mode":"bot","commit_author_app_migrated":true}`

func TestMigratedClaimDemotedToHostWithoutServerTokens(t *testing.T) {
	serverBroker := &BrokerConfig{TokenSource: "server"}
	cases := []struct {
		name     string
		broker   *BrokerConfig
		settings string
		wantMode string
		wantBot  bool
	}{
		{"migrated, server tokens", serverBroker, migratedSettings, "bot", true},
		{"migrated, local tokens", &BrokerConfig{TokenSource: "local"}, migratedSettings, "host", false},
		{"migrated, no broker", nil, migratedSettings, "host", false},
		{"deliberate bot, no broker", nil, `{"agent_git_identity_mode":"bot"}`, "bot", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &Daemon{
				cfg:        Config{Broker: c.broker},
				workspaces: map[string]*workspaceState{"ws": newWorkspaceState("ws", nil, "", nil, json.RawMessage(c.settings))},
			}
			task := Task{WorkspaceID: "ws", AgentGitIdentityMode: "bot", GitHubBotName: "app[bot]", GitHubBotEmail: "app@example.com"}
			d.demoteMigratedBotClaim(&task)
			if task.AgentGitIdentityMode != c.wantMode || (task.GitHubBotName != "") != c.wantBot {
				t.Fatalf("claim = (%q, %q), want mode %q bot=%v", task.AgentGitIdentityMode, task.GitHubBotName, c.wantMode, c.wantBot)
			}
		})
	}
}

func TestRetiredCommitAuthorAppFlagIsIgnored(t *testing.T) {
	serverBroker := &BrokerConfig{TokenSource: "server", RepoIDs: map[string]int64{"o/r": 42}}
	localBroker := &BrokerConfig{TokenSource: "local", RepoIDs: map[string]int64{"o/r": 42}}
	cases := []struct {
		name     string
		broker   *BrokerConfig
		settings string
		want     string
	}{
		{"flag on, server tokens, no mode", serverBroker, `{"commit_author_app":true}`, "host"},
		{"flag on, explicit host, server tokens", serverBroker, `{"commit_author_app":true,"agent_git_identity_mode":"host"}`, "host"},
		{"flag on and explicit bot", serverBroker, `{"commit_author_app":true,"agent_git_identity_mode":"bot"}`, "bot"},
		{"flag off", serverBroker, `{"commit_author_app":false}`, "host"},
		{"flag absent", serverBroker, `{}`, "host"},
		{"flag on, local tokens", localBroker, `{"commit_author_app":true}`, "host"},
		{"flag on, no broker", nil, `{"commit_author_app":true}`, "host"},
		{"explicit bot without flag", serverBroker, `{"agent_git_identity_mode":"bot"}`, "bot"},
		// What the SQL migration writes for a flagged workspace.
		{"migrated, server tokens", serverBroker, migratedSettings, "bot"},
		{"migrated, local tokens keeps host", localBroker, migratedSettings, "host"},
		{"migrated, no broker keeps host", nil, migratedSettings, "host"},
		{"migrated, GitHub disabled", serverBroker, `{"commit_author_app":true,"agent_git_identity_mode":"bot","commit_author_app_migrated":true,"github_enabled":false}`, "host"},
		{"deliberate bot (marker cleared), local tokens", localBroker, `{"commit_author_app":true,"agent_git_identity_mode":"bot"}`, "bot"},
		{"explicit bot, GitHub disabled", serverBroker, `{"agent_git_identity_mode":"bot","github_enabled":false}`, "host"},
		{"malformed settings", serverBroker, `{bad`, "host"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &Daemon{
				cfg: Config{Broker: c.broker},
				workspaces: map[string]*workspaceState{
					"ws": newWorkspaceState("ws", nil, "", nil, json.RawMessage(c.settings)),
				},
			}
			if got := d.workspaceAgentGitIdentityMode("ws"); got != c.want {
				t.Fatalf("workspaceAgentGitIdentityMode(%s) = %q, want %q", c.settings, got, c.want)
			}
		})
	}
}

func TestMigratedCommitAuthorAppWorkspaceUsesBrokerRoutedBotIdentity(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command(realGit, append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for k, v := range map[string]string{"user.name": "Host User", "user.email": "host@example.com"} {
		if out, err := exec.Command(realGit, "config", "--global", k, v).CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	remoteBare := filepath.Join(t.TempDir(), "o", "r.git")
	seed := filepath.Join(t.TempDir(), "seed")
	if out, err := exec.Command(realGit, "init", "--bare", "-b", "main", remoteBare).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	if out, err := exec.Command(realGit, "clone", remoteBare, seed).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	runGit(seed, "commit", "--allow-empty", "-m", "initial")
	runGit(seed, "push", "origin", "main")
	fakeGHDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeGHDir, "gh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(realGit)+":"+fakeGHDir)

	const workspaceID = "ws-legacy-migrate"
	const repoURL = "https://github.com/o/r.git"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+filepath.ToSlash(remoteBare)+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoURL)

	const botEmail = "99+multica-test-app[bot]@users.noreply.github.com"
	const botLogin = "multica-test-app[bot]"
	const wantBot = "Test Agent (Multica)|" + botEmail + "|" + botLogin + "|" + botEmail
	const wantHost = "Host User|host@example.com|Host User|host@example.com"

	cases := []struct {
		name       string
		settings   string
		claimBot   bool
		wantStatus int
		want       string
		mode       string
	}{
		{name: "migrated workspace (bot mode, flag left inert) commits as the bot, shared", settings: `{"commit_author_app":true,"agent_git_identity_mode":"bot"}`, claimBot: true, wantStatus: http.StatusOK, want: wantBot, mode: repoCheckoutModeShared},
		{name: "migrated workspace commits as the bot, isolated", settings: `{"commit_author_app":true,"agent_git_identity_mode":"bot"}`, claimBot: true, wantStatus: http.StatusOK, want: wantBot, mode: repoCheckoutModeIsolated},
		{name: "an unmigrated flag alone keeps the host identity", settings: `{"commit_author_app":true}`, claimBot: true, wantStatus: http.StatusOK, want: wantHost, mode: repoCheckoutModeShared},
		{name: "rollback to host mode returns host identity", settings: `{"commit_author_app":true,"agent_git_identity_mode":"host"}`, claimBot: true, wantStatus: http.StatusOK, want: wantHost, mode: repoCheckoutModeShared},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var identityMints atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/daemon/workspaces/"+workspaceID+"/repos" {
					_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
						WorkspaceID:  workspaceID,
						Repos:        []RepoData{{URL: repoURL}},
						ReposVersion: "v1",
						Settings:     json.RawMessage(c.settings),
					})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/github/token") {
					var req struct {
						Permissions map[string]string `json:"permissions"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					if len(req.Permissions) == 1 && req.Permissions["metadata"] == "read" {
						identityMints.Add(1)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"token":      "ghs_server_read_tok",
						"expires_at": time.Now().Add(time.Hour).UTC(),
						"bot_login":  botLogin,
					})
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			brokerCfg := &BrokerConfig{TokenSource: "server", RepoIDs: map[string]int64{"o/r": 42}}
			d := &Daemon{
				cfg:       Config{CLIVersion: "v1.0.0", SandboxMode: sandbox.ModeOn, Broker: brokerCfg},
				client:    NewClient(srv.URL),
				repoCache: repocache.New(t.TempDir(), slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil))),
				workspaces: map[string]*workspaceState{
					workspaceID: newWorkspaceState(workspaceID, nil, "", []RepoData{{URL: repoURL}}, json.RawMessage(c.settings)),
				},
				logger: slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)),
			}
			workDir := t.TempDir()
			task := Task{ID: "task-m", WorkspaceID: workspaceID, RemoteMCPDaemonToken: "daemon-tok", Agent: &AgentData{Name: "Test Agent"}}
			rb, err := applyRunBroker(sandbox.ModeOn, true, brokerCfg, d.brokerTokenSource(task), task, workDir, map[string]string{}, quietLog())
			if err != nil {
				t.Fatalf("applyRunBroker: %v", err)
			}
			defer rb.Close()
			active := newActiveRepoCheckoutTask(task, workDir)
			active.Broker = rb
			if c.claimBot {
				active.GitHubBotName, active.GitHubBotEmail = botLogin, botEmail
			}
			d.registerActiveRepoCheckoutTask("mat_m", active)
			body := fmt.Sprintf(`{"url":%q,"workspace_id":%q,"workdir":%q,"task_id":%q,"checkout_mode":%q}`, repoURL, workspaceID, workDir, task.ID, c.mode)
			req := httptest.NewRequest(http.MethodPost, "/repo/checkout", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer mat_m")
			rec := httptest.NewRecorder()
			d.repoCheckoutHandler().ServeHTTP(rec, req)
			if rec.Code != c.wantStatus {
				t.Fatalf("checkout status = %d, want %d: %s", rec.Code, c.wantStatus, rec.Body.String())
			}
			if got := identityMints.Load(); got != 0 {
				t.Fatalf("App identity mint calls = %d, want 0 (identity comes from the claim)", got)
			}
			if c.wantStatus != http.StatusOK {
				return
			}
			var res repocache.WorktreeResult
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			runGit(res.Path, "commit", "--allow-empty", "-m", "agent commit")
			if got := runGit(res.Path, "show", "-s", "--format=%an|%ae|%cn|%ce", "HEAD"); got != c.want {
				t.Fatalf("commit identity = %q, want %q", got, c.want)
			}
			for _, key := range []string{"credential.https://github.com.helper", "remote.origin.pushurl"} {
				if out, err := exec.Command(realGit, "-C", res.Path, "config", "--get-all", key).CombinedOutput(); err == nil && strings.TrimSpace(string(out)) != "" {
					t.Fatalf("git config %s = %q, want unset (no raw token path)", key, out)
				}
			}
		})
	}
}
