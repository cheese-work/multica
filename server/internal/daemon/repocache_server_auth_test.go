package daemon

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestServerModeBackgroundSyncSkipsWithoutNetworkOrPoisoningCache(t *testing.T) {
	t.Parallel()

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "unexpected network call", http.StatusInternalServerError)
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := Config{
		Broker: &BrokerConfig{
			TokenSource: "server",
			APIBase:     srv.URL,
			RepoIDs:     map[string]int64{"o/r": 42},
		},
	}
	d := New(cfg, logger)
	d.client = NewClient(srv.URL)
	d.repoCache = repocache.NewWithAuth(t.TempDir(), logger, repocache.RemoteAuthRequired, nil)
	d.workspaces["ws-1"] = newWorkspaceState("ws-1", nil, "v1", nil, nil)
	t.Cleanup(d.waitBackgroundSyncs)

	repoURL := "https://github.com/o/r.git"
	d.registerTaskRepos("ws-1", "task-bg", []RepoData{{URL: repoURL}})
	d.waitBackgroundSyncs()

	if hits != 0 {
		t.Fatalf("background sync made %d HTTP requests, want 0", hits)
	}
	if got := d.repoCache.Lookup("ws-1", repoURL); got != "" {
		t.Fatalf("background sync populated cache unexpectedly: %q", got)
	}
	if !strings.Contains(logBuf.String(), "skipping background") {
		t.Fatalf("expected secret-free skip diagnostic in logs, got:\n%s", logBuf.String())
	}
}

func TestServerModeRepoCheckoutAuthMatrix(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		var lerr error
		realGit, lerr = exec.LookPath("git")
		if lerr != nil {
			t.Fatalf("git not available: %v", lerr)
		}
	}
	t.Setenv("PATH", filepath.Dir(realGit)+":/usr/bin:/bin")

	remoteRoot := t.TempDir()
	// Create two bare repos in remoteRoot: o/r (repoID 42) and o/other (no RepoID).
	for _, slug := range []string{"o/r", "o/other"} {
		bare := filepath.Join(remoteRoot, slug+".git")
		if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(realGit, "init", "--bare", "-b", "main", bare).CombinedOutput(); err != nil {
			t.Fatalf("git init --bare %s: %s: %v", slug, out, err)
		}
		tmpWork := t.TempDir()
		run := func(args ...string) {
			cmd := exec.Command(realGit, append([]string{"-C", tmpWork}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %s: %v", args, out, err)
			}
		}
		run("init", "-b", "main")
		if err := os.WriteFile(filepath.Join(tmpWork, "README.md"), []byte(slug+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", "README.md")
		run("commit", "-m", "init "+slug)
		run("remote", "add", "origin", bare)
		run("push", "-u", "origin", "main")
	}

	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{
		Repos:  map[string]int64{"o/r": 42, "o/other": 99},
		Remote: remoteRoot,
	})

	// Route https://github.com/ -> gh.URL + "/git/" via GIT_CONFIG_* so RepoIdentity("https://github.com/o/r.git")
	// resolves "o/r" while git transport hits gatesuite's authenticated git-http-backend!
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+gh.URL+"/git/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")

	type tokenReqRecord struct {
		TaskID        string                      `json:"task_id"`
		LaunchPath    string                      `json:"launch_path"`
		RepoID        int64                       `json:"repo_id"`
		Permissions   map[string]string           `json:"permissions"`
		DaemonSandbox protocol.DaemonSandboxState `json:"daemon_sandbox"`
	}
	var (
		mu             sync.Mutex
		tokenReqs      []tokenReqRecord
		denyAttest     bool
		missingInstall bool
	)

	const (
		wsID       = "ws-srv"
		taskID     = "01a25696-2603-71f7-a984-728f4a65233f"
		repoA      = "https://github.com/o/r.git"
		repoB      = "https://github.com/o/other.git"
		agentToken = "mat_test_task_token"
	)

	// Minimal fake Multica server handling workspace repos and task token minting.
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/daemon/workspaces/"+wsID+"/repos":
			_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
				WorkspaceID:  wsID,
				Repos:        []RepoData{{URL: repoA}, {URL: repoB}},
				ReposVersion: "v1",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/daemon/tasks/"+taskID+"/github/token":
			var req tokenReqRecord
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			tokenReqs = append(tokenReqs, req)
			deny := denyAttest
			noInst := missingInstall
			mu.Unlock()
			if deny {
				http.Error(w, "stored daemon_sandbox is missing, unsafe or differs from the request", http.StatusForbidden)
				return
			}
			if noInst {
				http.Error(w, "no allowed GitHub App installation covers the configured repository", http.StatusForbidden)
				return
			}
			tok, exp, err := mintGatesuiteToken(gh, req.RepoID, req.Permissions)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      tok,
				"expires_at": exp,
				"bot_login":  "multica-test-app[bot]",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cacheRoot := t.TempDir()
	cfg := Config{
		Broker: &BrokerConfig{
			TokenSource: "server",
			APIBase:     gh.URL,
			RepoIDs:     map[string]int64{"o/r": 42}, // Note: o/other intentionally has NO RepoID!
		},
		WorkspacesRoot: t.TempDir(),
	}
	d := New(cfg, logger)
	d.client = NewClient(apiSrv.URL)
	d.repoCache = repocache.NewWithAuth(cacheRoot, logger, repocache.RemoteAuthRequired, nil)
	d.workspaces[wsID] = newWorkspaceState(wsID, nil, "v1", nil, nil)
	t.Cleanup(d.waitBackgroundSyncs)

	taskWorkDir := t.TempDir()
	goodSandbox := protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}}
	d.registerActiveRepoCheckoutTask(agentToken, activeRepoCheckoutTask{
		WorkspaceID:        wsID,
		TaskID:             taskID,
		AgentName:          "x99-agy-hydrogen",
		WorkDir:            taskWorkDir,
		DaemonToken:        "mdt_test",
		HasSandboxSnapshot: true,
		DaemonSandbox:      goodSandbox,
	})

	doCheckout := func(repoURL string) (int, string) {
		body, _ := json.Marshal(repoCheckoutRequest{
			URL: repoURL, WorkspaceID: wsID, WorkDir: taskWorkDir, TaskID: taskID, CheckoutMode: repoCheckoutModeIsolated,
		})
		req := httptest.NewRequest(http.MethodPost, "/repo/checkout", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+agentToken)
		rec := httptest.NewRecorder()
		d.repoCheckoutHandler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. Missing RepoID (repoB = o/other): explicit error, zero mints, zero git HTTP calls.
	code, respBody := doCheckout(repoB)
	if code == http.StatusOK {
		t.Fatalf("missing RepoID checkout succeeded unexpectedly: %s", respBody)
	}
	if len(gh.Mints()) != 0 || len(gh.Calls()) != 0 {
		t.Fatalf("missing RepoID minted or called GitHub: mints=%+v calls=%+v", gh.Mints(), gh.Calls())
	}

	// 2. Denied sandbox attestation: RequestDaemonGitHubToken returns 403 -> zero mints, zero git HTTP calls.
	mu.Lock()
	denyAttest = true
	mu.Unlock()
	code, respBody = doCheckout(repoA)
	if code == http.StatusOK {
		t.Fatalf("denied attestation checkout succeeded unexpectedly: %s", respBody)
	}
	if len(gh.Mints()) != 0 {
		t.Fatalf("denied attestation minted GitHub token: %+v", gh.Mints())
	}
	mu.Lock()
	denyAttest = false
	mu.Unlock()

	// 3. Missing installation: RequestDaemonGitHubToken returns 403 -> zero mints, zero git HTTP calls.
	mu.Lock()
	missingInstall = true
	mu.Unlock()
	code, respBody = doCheckout(repoA)
	if code == http.StatusOK {
		t.Fatalf("missing installation checkout succeeded unexpectedly: %s", respBody)
	}
	if len(gh.Mints()) != 0 {
		t.Fatalf("missing installation minted GitHub token: %+v", gh.Mints())
	}
	mu.Lock()
	missingInstall = false
	mu.Unlock()

	// 4. IntakeRun pinned to repoB attempting repoA: refused BEFORE ensureRepoReady / token mint!
	d.registerActiveRepoCheckoutTask("mat_intake", activeRepoCheckoutTask{
		WorkspaceID:        wsID,
		TaskID:             taskID,
		AgentName:          "x99-agy-hydrogen",
		WorkDir:            taskWorkDir,
		DaemonToken:        "mdt_test",
		IntakeRun:          true,
		PinnedRepo:         repoB,
		PinnedBranch:       "feature/pr",
		HasSandboxSnapshot: true,
		DaemonSandbox:      goodSandbox,
	})
	intakeBody, _ := json.Marshal(repoCheckoutRequest{
		URL: repoA, WorkspaceID: wsID, WorkDir: taskWorkDir, TaskID: taskID,
	})
	intakeReq := httptest.NewRequest(http.MethodPost, "/repo/checkout", bytes.NewReader(intakeBody))
	intakeReq.Header.Set("Authorization", "Bearer mat_intake")
	intakeRec := httptest.NewRecorder()
	d.repoCheckoutHandler().ServeHTTP(intakeRec, intakeReq)
	if intakeRec.Code != http.StatusForbidden {
		t.Fatalf("intake foreign repo status = %d, want 403", intakeRec.Code)
	}
	if len(gh.Mints()) != 0 {
		t.Fatalf("intake foreign repo minted token: %+v", gh.Mints())
	}

	// 5. Valid checkout of repoA: mints ONLY for repoA (42) with contents:read+metadata:read and canonical launch_path,
	// does NOT mint for repoB even though workspace repos returned [repoA, repoB], and revokes immediately!
	code, respBody = doCheckout(repoA)
	if code != http.StatusOK {
		t.Fatalf("valid checkout of repoA failed (%d): %s\nlog:\n%s", code, respBody, logBuf.String())
	}
	gh.AssertClean(t, 42, gatesuite.Perms{"contents": "read", "metadata": "read"})
	mints := gh.Mints()
	if len(mints) != 2 {
		t.Fatalf("expected 2 mints for repoA (cold clone + pre-checkout fetch), got %d: %+v", len(mints), mints)
	}
	mu.Lock()
	lastReq := tokenReqs[len(tokenReqs)-1]
	mu.Unlock()
	wantLaunch := filepath.Join(filepath.Clean(taskWorkDir), "r")
	if lastReq.LaunchPath != wantLaunch {
		t.Fatalf("launch_path = %q, want canonical descendant %q", lastReq.LaunchPath, wantLaunch)
	}
	revokeCalls := 0
	for _, c := range gh.Calls() {
		if c == "DELETE /installation/token 204" {
			revokeCalls++
		}
	}
	if revokeCalls != len(mints) {
		t.Fatalf("revoke calls = %d, want %d (calls=%v)", revokeCalls, len(mints), gh.Calls())
	}

	// Secret scan across logs, cache root, and checkout dir.
	for i := 1; i <= len(mints); i++ {
		tok := gh.Token(i)
		b64Tok := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
		for _, needle := range []string{tok, b64Tok} {
			if strings.Contains(logBuf.String(), needle) {
				t.Fatalf("daemon logs contain secret/encoded form")
			}
			for _, root := range []string{cacheRoot, taskWorkDir} {
				_ = filepath.WalkDir(root, func(p string, entry os.DirEntry, werr error) error {
					if werr != nil || entry.IsDir() {
						return nil
					}
					if b, rerr := os.ReadFile(p); rerr == nil && bytes.Contains(b, []byte(needle)) {
						t.Fatalf("disk file %s contains secret/encoded form", p)
					}
					return nil
				})
			}
		}
	}
}

func mintGatesuiteToken(gh *gatesuite.GitHub, repoID int64, perms map[string]string) (string, time.Time, error) {
	now := time.Now()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": gh.AppID,
	}).SignedString(gh.Key)
	if err != nil {
		return "", time.Time{}, err
	}
	body, _ := json.Marshal(map[string]any{"repository_ids": []int64{repoID}, "permissions": perms})
	req, err := http.NewRequest(http.MethodPost, gh.URL+"/app/installations/77/access_tokens", bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		return "", time.Time{}, errors.New(string(raw))
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", time.Time{}, err
	}
	return out.Token, out.ExpiresAt, nil
}
