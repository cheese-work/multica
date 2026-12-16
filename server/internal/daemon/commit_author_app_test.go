package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

func TestRepoCheckoutCommitAuthorAppIdentityMatrix(t *testing.T) {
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
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	runGitAt := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(realGit, append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	setGlobal := func(k, v string) {
		t.Helper()
		cmd := exec.Command(realGit, "config", "--global", k, v)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config --global %s: %v\n%s", k, err, out)
		}
	}
	setGlobal("user.name", "Host User")
	setGlobal("user.email", "host@example.com")
	setGlobal("author.name", "Host Explicit Author")
	setGlobal("author.email", "host-author@example.com")

	// Create a bare remote source repository with one initial commit on main.
	remoteRoot := t.TempDir()
	remoteBare := filepath.Join(remoteRoot, "o", "r.git")
	if err := os.MkdirAll(filepath.Dir(remoteBare), 0o755); err != nil {
		t.Fatal(err)
	}
	seedWork := filepath.Join(t.TempDir(), "seed")
	if out, err := exec.Command(realGit, "init", "--bare", "-b", "main", remoteBare).CombinedOutput(); err != nil {
		t.Fatalf("init bare: %v\n%s", err, out)
	}
	if out, err := exec.Command(realGit, "clone", remoteBare, seedWork).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	runGitAt(seedWork, "commit", "--allow-empty", "-m", "initial")
	runGitAt(seedWork, "push", "origin", "main")

	fakeGHDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeGHDir, "gh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(realGit)+":"+fakeGHDir)

	// Fake GitHub server supporting token revocation for Tokens.GitIdentity.
	var revokeCalls atomic.Int32
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
			revokeCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer fakeGH.Close()

	const workspaceID = "ws-commit-author"
	const taskID = "task-commit-author"
	repoURL := "https://github.com/o/r.git"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+filepath.ToSlash(remoteBare)+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoURL)

	type tc struct {
		name         string
		settings     string
		tokenSource  string
		checkoutMode string
		refuseMint   bool
		wantMint     int32
		wantStatus   int
		wantIdentity string
	}
	const hostIdent = "Host Explicit Author|host-author@example.com|Host User|host@example.com"
	const appIdent = "multica-test-app[bot]|multica-test-app[bot]@users.noreply.github.com|multica-test-app[bot]|multica-test-app[bot]@users.noreply.github.com"

	cases := []tc{
		{
			name:         "default off keeps host identity",
			settings:     `{}`,
			tokenSource:  "server",
			checkoutMode: repoCheckoutModeShared,
			wantMint:     0,
			wantStatus:   http.StatusOK,
			wantIdentity: hostIdent,
		},
		{
			name:         "explicit off keeps host identity",
			settings:     `{"commit_author_app":false,"github_enabled":false}`,
			tokenSource:  "server",
			checkoutMode: repoCheckoutModeShared,
			wantMint:     0,
			wantStatus:   http.StatusOK,
			wantIdentity: hostIdent,
		},
		{
			name:         "on with local token source changes nothing",
			settings:     `{"commit_author_app":true,"github_enabled":false}`,
			tokenSource:  "local",
			checkoutMode: repoCheckoutModeShared,
			wantMint:     0,
			wantStatus:   http.StatusOK,
			wantIdentity: hostIdent,
		},
		{
			name:         "on with server token source sets App author and committer in shared checkout",
			settings:     `{"commit_author_app":true,"github_enabled":false}`,
			tokenSource:  "server",
			checkoutMode: repoCheckoutModeShared,
			wantMint:     1,
			wantStatus:   http.StatusOK,
			wantIdentity: appIdent,
		},
		{
			name:         "on with server token source sets App author and committer in isolated checkout",
			settings:     `{"commit_author_app":true,"github_enabled":false}`,
			tokenSource:  "server",
			checkoutMode: repoCheckoutModeIsolated,
			wantMint:     1,
			wantStatus:   http.StatusOK,
			wantIdentity: appIdent,
		},
		{
			name:        "on with server token source fails closed when token endpoint refuses",
			settings:    `{"commit_author_app":true,"github_enabled":false}`,
			tokenSource: "server",
			refuseMint:  true,
			wantMint:    1,
			wantStatus:  http.StatusInternalServerError,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			revokeCalls.Store(0)
			var identityMintCalls atomic.Int32
			var repoReadMintCalls atomic.Int32
			workDir := t.TempDir()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/daemon/workspaces/"+workspaceID+"/repos":
					_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
						WorkspaceID:  workspaceID,
						Repos:        []RepoData{{URL: repoURL}},
						ReposVersion: "v1",
						Settings:     json.RawMessage(c.settings),
					})
				case r.Method == http.MethodPost && r.URL.Path == "/api/daemon/tasks/"+taskID+"/github/token":
					var req struct {
						TaskID      string            `json:"task_id"`
						LaunchPath  string            `json:"launch_path"`
						RepoID      int64             `json:"repo_id"`
						Permissions map[string]string `json:"permissions"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode mint req: %v", err)
					}
					isIdentityMint := len(req.Permissions) == 1 && req.Permissions["metadata"] == "read"
					if isIdentityMint {
						identityMintCalls.Add(1)
					} else {
						repoReadMintCalls.Add(1)
					}
					if c.refuseMint && isIdentityMint {
						http.Error(w, "token source disabled", http.StatusForbidden)
						return
					}
					if req.TaskID != taskID {
						t.Errorf("mint task_id = %q, want %q", req.TaskID, taskID)
					}
					if !strings.HasPrefix(req.LaunchPath, workDir+string(filepath.Separator)) {
						t.Errorf("mint launch_path = %q, want descendant of %q", req.LaunchPath, workDir)
					}
					if _, hasPR := req.Permissions["pull_requests"]; hasPR {
						t.Errorf("mint requested disallowed pull_requests permission: %v", req.Permissions)
					}
					if req.Permissions["contents"] == "write" {
						t.Errorf("mint requested write permission: %v", req.Permissions)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"token":      "ghs_server_identity_tok",
						"expires_at": time.Now().Add(time.Hour).UTC(),
						"bot_login":  "multica-test-app[bot]",
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			brokerCfg := &BrokerConfig{
				TokenSource: c.tokenSource,
				APIBase:     fakeGH.URL,
				RepoIDs:     map[string]int64{"o/r": 42},
			}
			if c.tokenSource == "local" {
				gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
				brokerCfg = brokerTestConfig(t, gh)
			}
			cache := repocache.New(t.TempDir(), slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)))
			client := NewClient(srv.URL)
			d := &Daemon{
				cfg: Config{
					CLIVersion:  "v1.0.0",
					SandboxMode: sandbox.ModeOn,
					Broker:      brokerCfg,
				},
				client:    client,
				repoCache: cache,
				workspaces: map[string]*workspaceState{
					workspaceID: newWorkspaceState(workspaceID, nil, "", []RepoData{{URL: repoURL}}, json.RawMessage(c.settings)),
				},
				logger: slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)),
			}
			task := Task{ID: taskID, WorkspaceID: workspaceID, RemoteMCPDaemonToken: "daemon-tok", Agent: &AgentData{Name: "Test Agent"}}
			rb, err := applyRunBroker(sandbox.ModeOn, true, brokerCfg, d.brokerTokenSource(task), task, workDir, map[string]string{}, quietLog())
			if err != nil {
				t.Fatalf("applyRunBroker: %v", err)
			}
			defer rb.Close()
			active := newActiveRepoCheckoutTask(task, workDir)
			active.Broker = rb
			d.registerActiveRepoCheckoutTask("mat_tok", active)

			reqBody := fmt.Sprintf(`{"url":%q,"workspace_id":%q,"workdir":%q,"task_id":%q,"checkout_mode":%q}`, repoURL, workspaceID, workDir, taskID, c.checkoutMode)
			req := httptest.NewRequest(http.MethodPost, "/repo/checkout", strings.NewReader(reqBody))
			req.Header.Set("Authorization", "Bearer mat_tok")
			rec := httptest.NewRecorder()
			d.repoCheckoutHandler().ServeHTTP(rec, req)
			if rec.Code != c.wantStatus {
				t.Fatalf("checkout status = %d, want %d: %s", rec.Code, c.wantStatus, rec.Body.String())
			}
			if got := identityMintCalls.Load(); got != c.wantMint {
				t.Fatalf("identity mint calls = %d, want %d", got, c.wantMint)
			}
			wantRepoRead := int32(0)
			if c.tokenSource == "server" {
				wantRepoRead = 2
			}
			if got := repoReadMintCalls.Load(); got != wantRepoRead {
				t.Fatalf("repocache read mint calls = %d, want %d", got, wantRepoRead)
			}
			if c.wantStatus != http.StatusOK {
				if c.refuseMint {
					pinned := rb.isPinned(repoURL)
					rb.mu.Lock()
					closed := rb.closed
					rb.mu.Unlock()
					if pinned || !closed {
						t.Fatalf("broker state after refused App identity mint: pinned=%t closed=%t; want pinned=false closed=true", pinned, closed)
					}
					if err := broker.Push(context.Background(), rb.Socket, seedWork, io.Discard); err == nil {
						t.Fatal("expected broker.Push to be refused when App identity mint fails")
					}
				}
				return
			}
			wantTotalRevokes := c.wantMint + wantRepoRead
			if wantTotalRevokes > 0 && revokeCalls.Load() != wantTotalRevokes {
				t.Fatalf("revoke calls = %d, want %d", revokeCalls.Load(), wantTotalRevokes)
			}

			var res repocache.WorktreeResult
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatalf("decode checkout response: %v", err)
			}
			runGitAt(res.Path, "commit", "--allow-empty", "-m", "agent commit")
			gotIdent := runGitAt(res.Path, "show", "-s", "--format=%an|%ae|%cn|%ce", "HEAD")
			if gotIdent != c.wantIdentity {
				t.Fatalf("commit identity = %q, want %q", gotIdent, c.wantIdentity)
			}
		})
	}
}

func TestRepoCheckoutCommitAuthorAppRevertsToHostWhenToggledOff(t *testing.T) {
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
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	runGitAt := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command(realGit, append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command(realGit, "config", "--global", "user.name", "Host User").CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	if out, err := exec.Command(realGit, "config", "--global", "user.email", "host@example.com").CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}

	remoteBare := filepath.Join(t.TempDir(), "o", "r.git")
	seedWork := filepath.Join(t.TempDir(), "seed")
	if out, err := exec.Command(realGit, "init", "--bare", "-b", "main", remoteBare).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	if out, err := exec.Command(realGit, "clone", remoteBare, seedWork).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	runGitAt(seedWork, "commit", "--allow-empty", "-m", "initial")
	runGitAt(seedWork, "push", "origin", "main")

	fakeGHDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeGHDir, "gh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(realGit)+":"+fakeGHDir)
	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer fakeGH.Close()

	const workspaceID = "ws-toggle"
	const repoURL = "https://github.com/o/r.git"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+filepath.ToSlash(remoteBare)+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoURL)

	var currentSettings atomic.Value
	currentSettings.Store(`{"commit_author_app":true,"github_enabled":false}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/daemon/workspaces/"+workspaceID+"/repos":
			_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
				WorkspaceID:  workspaceID,
				Repos:        []RepoData{{URL: repoURL}},
				ReposVersion: "v1",
				Settings:     json.RawMessage(currentSettings.Load().(string)),
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/github/token"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "ghs_server_identity_tok",
				"expires_at": time.Now().Add(time.Hour).UTC(),
				"bot_login":  "multica-test-app[bot]",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cache := repocache.New(t.TempDir(), slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)))
	brokerCfg := &BrokerConfig{TokenSource: "server", APIBase: fakeGH.URL, RepoIDs: map[string]int64{"o/r": 42}}
	d := &Daemon{
		cfg:        Config{CLIVersion: "v1.0.0", SandboxMode: sandbox.ModeOn, Broker: brokerCfg},
		client:     NewClient(srv.URL),
		repoCache:  cache,
		workspaces: map[string]*workspaceState{workspaceID: newWorkspaceState(workspaceID, nil, "", []RepoData{{URL: repoURL}}, nil)},
		logger:     slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)),
	}

	workDir := t.TempDir()
	for _, mode := range []string{repoCheckoutModeShared, repoCheckoutModeIsolated} {
		modeDir := filepath.Join(workDir, mode)
		if err := os.MkdirAll(modeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		currentSettings.Store(`{"commit_author_app":true,"github_enabled":false}`)
		runCheckout := func(taskID string) string {
			task := Task{ID: taskID, WorkspaceID: workspaceID, RemoteMCPDaemonToken: "daemon-tok", Agent: &AgentData{Name: "Test Agent"}}
			rb, err := applyRunBroker(sandbox.ModeOn, true, brokerCfg, d.brokerTokenSource(task), task, modeDir, map[string]string{}, quietLog())
			if err != nil {
				t.Fatalf("applyRunBroker: %v", err)
			}
			defer rb.Close()
			active := newActiveRepoCheckoutTask(task, modeDir)
			active.Broker = rb
			tok := "mat_" + taskID
			d.registerActiveRepoCheckoutTask(tok, active)
			defer d.clearActiveRepoCheckoutTask(tok)
			reqBody := fmt.Sprintf(`{"url":%q,"workspace_id":%q,"workdir":%q,"task_id":%q,"checkout_mode":%q}`, repoURL, workspaceID, modeDir, taskID, mode)
			req := httptest.NewRequest(http.MethodPost, "/repo/checkout", strings.NewReader(reqBody))
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			d.repoCheckoutHandler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("checkout %s (%s) = %d: %s", taskID, mode, rec.Code, rec.Body.String())
			}
			var res repocache.WorktreeResult
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			runGitAt(res.Path, "commit", "--allow-empty", "-m", "commit "+taskID)
			return runGitAt(res.Path, "show", "-s", "--format=%an|%ae|%cn|%ce", "HEAD")
		}
		gotOn := runCheckout("task-on-" + mode)
		if wantApp := "multica-test-app[bot]|multica-test-app[bot]@users.noreply.github.com|multica-test-app[bot]|multica-test-app[bot]@users.noreply.github.com"; gotOn != wantApp {
			t.Fatalf("%s on: identity = %q, want %q", mode, gotOn, wantApp)
		}
		currentSettings.Store(`{"commit_author_app":false,"github_enabled":false}`)
		gotOff := runCheckout("task-off-" + mode)
		if wantHost := "Host User|host@example.com|Host User|host@example.com"; gotOff != wantHost {
			t.Fatalf("%s toggled off: identity = %q, want %q", mode, gotOff, wantHost)
		}
	}
}
