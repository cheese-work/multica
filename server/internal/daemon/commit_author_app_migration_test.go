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

// CHE-12618: the retired settings.commit_author_app opt-in maps to
// broker-routed Managed Bot mode on a daemon that holds server-minted tokens.

func TestLegacyCommitAuthorAppMapsToBotMode(t *testing.T) {
	serverBroker := &BrokerConfig{TokenSource: "server", RepoIDs: map[string]int64{"o/r": 42}}
	localBroker := &BrokerConfig{TokenSource: "local", RepoIDs: map[string]int64{"o/r": 42}}
	cases := []struct {
		name     string
		broker   *BrokerConfig
		settings string
		want     string
	}{
		{"legacy on, server tokens", serverBroker, `{"commit_author_app":true}`, "bot"},
		{"legacy on, explicit host, server tokens", serverBroker, `{"commit_author_app":true,"agent_git_identity_mode":"host"}`, "bot"},
		{"legacy on and explicit bot", serverBroker, `{"commit_author_app":true,"agent_git_identity_mode":"bot"}`, "bot"},
		{"legacy off", serverBroker, `{"commit_author_app":false}`, "host"},
		{"legacy absent", serverBroker, `{}`, "host"},
		{"legacy on, local tokens change nothing", localBroker, `{"commit_author_app":true}`, "host"},
		{"legacy on, no broker changes nothing", nil, `{"commit_author_app":true}`, "host"},
		{"legacy on, GitHub disabled falls back to legacy path", serverBroker, `{"commit_author_app":true,"github_enabled":false}`, "host"},
		{"explicit bot without legacy", serverBroker, `{"agent_git_identity_mode":"bot"}`, "bot"},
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

func TestLegacyCommitAuthorAppCheckoutUsesBrokerRoutedBotIdentity(t *testing.T) {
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
		{name: "legacy settings commit as the bot, shared", settings: `{"commit_author_app":true}`, claimBot: true, wantStatus: http.StatusOK, want: wantBot, mode: repoCheckoutModeShared},
		{name: "legacy settings commit as the bot, isolated", settings: `{"commit_author_app":true}`, claimBot: true, wantStatus: http.StatusOK, want: wantBot, mode: repoCheckoutModeIsolated},
		{name: "explicit bot plus legacy flag is not overwritten by the App identity", settings: `{"commit_author_app":true,"agent_git_identity_mode":"bot"}`, claimBot: true, wantStatus: http.StatusOK, want: wantBot, mode: repoCheckoutModeShared},
		{name: "legacy settings fail closed when the claim carries no bot identity", settings: `{"commit_author_app":true}`, claimBot: false, wantStatus: http.StatusInternalServerError, mode: repoCheckoutModeShared},
		{name: "rollback to commit_author_app false and host mode returns host identity", settings: `{"commit_author_app":false,"agent_git_identity_mode":"host"}`, claimBot: true, wantStatus: http.StatusOK, want: wantHost, mode: repoCheckoutModeShared},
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
