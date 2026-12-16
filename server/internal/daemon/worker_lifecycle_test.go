//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWorkerLifecycleHelperProcess is a real OS subprocess helper for
// TestWorkerQuiesceRetainsPipeTaskPortAndRunAPIBeforeFinalCleanup. It acts as
// a live provider CLI (--version probe + streaming JSON pipe) that stays alive
// across Daemon.Quiesce and exits only when signalled or when its parent kills it.
func TestWorkerLifecycleHelperProcess(t *testing.T) {
	if os.Getenv("MULTICA_TEST_WORKER_ENV_HELPER") == "1" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	if os.Getenv("MULTICA_TEST_WORKER_PIPE_HELPER") != "1" {
		return
	}
	for _, arg := range os.Args[1:] {
		if arg == "--version" {
			fmt.Println("2.1.100 (Claude Code)")
			os.Exit(0)
		}
	}
	readyFile := os.Getenv("MULTICA_TEST_PIPE_READY_FILE")
	afterFile := os.Getenv("MULTICA_TEST_PIPE_AFTER_FILE")
	doneFile := os.Getenv("MULTICA_TEST_PIPE_DONE_FILE")
	envDumpFile := os.Getenv("MULTICA_TEST_PIPE_ENV_FILE")

	if envDumpFile != "" {
		dump, _ := json.Marshal(map[string]string{
			"MULTICA_DAEMON_PORT": os.Getenv("MULTICA_TEST_CAPTURED_DAEMON_PORT"),
			"MULTICA_TOKEN":       os.Getenv("MULTICA_TEST_CAPTURED_TOKEN"),
			"MULTICA_TASK_ID":     os.Getenv("MULTICA_TEST_CAPTURED_TASK_ID"),
		})
		_ = os.WriteFile(envDumpFile, dump, 0o600)
	}

	// Emit initial stream-json system + assistant pipe message before quiesce.
	fmt.Println(`{"type":"system","session_id":"pipe-sess-1"}`)
	fmt.Println(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"pipe-before-quiesce"}]}}`)
	if readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("ready\n"), 0o600)
	}

	// Wait for after-quiesce trigger, then emit a second pipe frame.
	deadline := time.Now().Add(60 * time.Second)
	afterEmitted := false
	for time.Now().Before(deadline) {
		if !afterEmitted && afterFile != "" {
			if _, err := os.Stat(afterFile); err == nil {
				fmt.Println(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"pipe-after-quiesce"}]}}`)
				afterEmitted = true
			}
		}
		if doneFile != "" {
			if _, err := os.Stat(doneFile); err == nil {
				fmt.Println(`{"type":"result","subtype":"success","is_error":false,"session_id":"pipe-sess-1","result":"pipe-completed"}`)
				os.Exit(0)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "pipe helper timed out waiting for done signal")
	os.Exit(1)
}

func waitForTestFile(t *testing.T, path string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && len(data) > 0 {
			return data
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for file %s", path)
	return nil
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestWorkerQuiesceRetainsPipeTaskPortAndRunAPIBeforeFinalCleanup(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		var lookErr error
		realGit, lookErr = exec.LookPath("git")
		if lookErr != nil {
			t.Skip("git not available")
		}
	}
	t.Setenv("PATH", filepath.Dir(realGit)+":/usr/bin:/bin")

	// Build a local bare repo so /repo/checkout runs a real git worktree checkout.
	bareRoot := t.TempDir()
	bareDir := filepath.Join(bareRoot, "origin.git")
	seedDir := filepath.Join(bareRoot, "seed")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + filepath.Dir(realGit) + ":/usr/bin:/bin",
			"HOME=" + bareRoot,
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.test",
			"GIT_TERMINAL_PROMPT=0",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(bareRoot, "init", "--bare", "-b", "main", bareDir)
	runGit(bareRoot, "init", "-b", "main", seedDir)
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seedDir, "add", "README.md")
	runGit(seedDir, "commit", "-m", "initial")
	runGit(seedDir, "push", bareDir, "main")

	const repoURL = "https://github.com/example/slice2-test.git"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+bareDir+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoURL)

	tmpHome := t.TempDir()
	redirectTestHome(t, tmpHome)
	workspacesRoot := filepath.Join(tmpHome, "workspaces")
	if err := os.MkdirAll(workspacesRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a tiny wrapper executable for claude that invokes this test binary's
	// TestWorkerLifecycleHelperProcess mode.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pipeDir := t.TempDir()
	readyFile := filepath.Join(pipeDir, "ready")
	afterFile := filepath.Join(pipeDir, "after")
	doneFile := filepath.Join(pipeDir, "done")
	envDumpFile := filepath.Join(pipeDir, "env.json")
	t.Cleanup(func() {
		_ = os.WriteFile(doneFile, []byte("done\n"), 0o600)
	})

	wrapperPath := filepath.Join(t.TempDir(), "claude")
	wrapperScript := fmt.Sprintf("#!/bin/sh\nexport MULTICA_TEST_WORKER_PIPE_HELPER=1\nexport MULTICA_TEST_PIPE_READY_FILE=%q\nexport MULTICA_TEST_PIPE_AFTER_FILE=%q\nexport MULTICA_TEST_PIPE_DONE_FILE=%q\nexport MULTICA_TEST_PIPE_ENV_FILE=%q\nexport MULTICA_TEST_CAPTURED_DAEMON_PORT=\"$MULTICA_DAEMON_PORT\"\nexport MULTICA_TEST_CAPTURED_TOKEN=\"$MULTICA_TOKEN\"\nexport MULTICA_TEST_CAPTURED_TASK_ID=\"$MULTICA_TASK_ID\"\nexec %q -test.run=^TestWorkerLifecycleHelperProcess$ -- \"$@\"\n",
		readyFile, afterFile, doneFile, envDumpFile, exe)
	if err := os.WriteFile(wrapperPath, []byte(wrapperScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Prepare CLI config token so resolveAuth succeeds.
	profileDir := filepath.Join(tmpHome, ".multica", "profiles", "worker-slice2")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "config.json"), []byte(`{"token":"pat_test_daemon"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const (
		wsID      = "ws-slice2"
		runtimeID = "rt-claude-1"
		agentID   = "agent-1"
		task1ID   = "task-pipe-1"
		task2ID   = "task-pipe-2"
		task1Tok  = "mat_slice2_task1"
		task2Tok  = "mat_slice2_task2"
		mdt1Tok   = "mdt_slice2_task1"
	)

	var (
		claimMu          sync.Mutex
		claimCalls       int
		allowTask2Claim  atomic.Bool
		browserLeaseHits atomic.Int32
		pipeMessagesMu   sync.Mutex
		pipeMessages     []string
		task1Completed   atomic.Bool
		task2Completed   atomic.Bool
	)

	var (
		logMu  sync.Mutex
		logBuf bytes.Buffer
	)
	testLogWriter := &syncWriter{mu: &logMu, buf: &logBuf}
	t.Cleanup(func() {
		if t.Failed() {
			logMu.Lock()
			out := logBuf.String()
			logMu.Unlock()
			t.Logf("daemon logs:\n%s", out)
		}
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/daemon/auth/renew":
			_, _ = w.Write([]byte(`{"token":"pat_test_daemon"}`))
		case r.URL.Path == "/api/daemon/workspaces":
			_ = json.NewEncoder(w).Encode([]WorkspaceInfo{{ID: wsID, Name: "Slice2 WS"}})
		case r.URL.Path == "/api/daemon/workspaces/"+wsID+"/repos":
			_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
				WorkspaceID:  wsID,
				Repos:        []RepoData{{URL: repoURL}},
				ReposVersion: "v1",
			})
		case r.URL.Path == "/api/daemon/workspaces/"+wsID+"/settings":
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/api/daemon/workspaces/"+wsID+"/runtime-profiles":
			_ = json.NewEncoder(w).Encode(RuntimeProfilesResponse{WorkspaceID: wsID})
		case r.URL.Path == "/api/daemon/register":
			_ = json.NewEncoder(w).Encode(RegisterResponse{
				Runtimes:     []Runtime{{ID: runtimeID, Name: "claude-worker", Provider: "claude", Status: "online"}},
				Repos:        []RepoData{{URL: repoURL}},
				ReposVersion: "v1",
			})
		case r.URL.Path == "/api/daemon/runtimes/"+runtimeID+"/heartbeat":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/daemon/tasks/claim":
			claimMu.Lock()
			claimCalls++
			callNum := claimCalls
			claimMu.Unlock()
			if callNum == 1 {
				_ = json.NewEncoder(w).Encode(claimTasksResult{
					Tasks: []*Task{{
						ID:                   task1ID,
						WorkspaceID:          wsID,
						RuntimeID:            runtimeID,
						AgentID:              agentID,
						IssueID:              "issue-slice2-1",
						AuthToken:            task1Tok,
						RemoteMCPDaemonToken: mdt1Tok,
						Repos:                []RepoData{{URL: repoURL}},
						Agent:                &AgentData{ID: agentID, Name: "claude-worker"},
					}},
				})
				return
			}
			if allowTask2Claim.Swap(false) {
				_ = json.NewEncoder(w).Encode(claimTasksResult{
					Tasks: []*Task{{
						ID:          task2ID,
						WorkspaceID: wsID,
						RuntimeID:   runtimeID,
						AgentID:     agentID,
						IssueID:     "issue-slice2-2",
						AuthToken:   task2Tok,
						Agent:       &AgentData{ID: agentID, Name: "claude-worker"},
					}},
				})
				return
			}
			_, _ = w.Write([]byte(`{"tasks":[]}`))
		case r.URL.Path == "/api/daemon/tasks/"+task1ID+"/messages":
			body, _ := io.ReadAll(r.Body)
			pipeMessagesMu.Lock()
			pipeMessages = append(pipeMessages, string(body))
			pipeMessagesMu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/daemon/tasks/"+task1ID+"/browser-leases":
			if got := r.Header.Get("Authorization"); got != "Bearer "+mdt1Tok {
				http.Error(w, "bad mdt token: "+got, http.StatusUnauthorized)
				return
			}
			browserLeaseHits.Add(1)
			_, _ = w.Write([]byte(`{"lease_id":"lease-slice2"}`))
		case r.URL.Path == "/api/daemon/tasks/"+task1ID+"/complete":
			task1Completed.Store(true)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/daemon/tasks/"+task2ID+"/complete":
			task2Completed.Store(true)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case strings.HasPrefix(r.URL.Path, "/api/daemon/tasks/"):
			if strings.HasSuffix(r.URL.Path, "/status") {
				_, _ = w.Write([]byte(`{"status":"running"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)

	healthPort := func() int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		return p
	}()
	d := New(Config{
		ServerBaseURL:      srv.URL,
		DaemonID:           "daemon-slice2",
		DeviceName:         "test-linux",
		CLIVersion:         "0.14.1-test",
		Profile:            "worker-slice2",
		WorkspacesRoot:     workspacesRoot,
		HealthPort:         healthPort,
		TaskListenAddr:     "127.0.0.1:0",
		WorkerMode:         true,
		MaxConcurrentTasks: 2,
		PollInterval:       25 * time.Millisecond,
		HeartbeatInterval:  time.Hour,
		GCEnabled:          false,
		Agents: map[string]AgentEntry{
			"claude": {Path: wrapperPath},
		},
	}, slog.New(slog.NewTextHandler(testLogWriter, &slog.HandlerOptions{Level: slog.LevelDebug})))
	d.cancelPollInterval = 5 * time.Second
	d.executionEnvironmentCommand = nil
	t.Cleanup(d.waitBackgroundSyncs)

	taskListenAddr, err := d.StartTaskListener()
	if err != nil {
		t.Fatalf("StartTaskListener: %v", err)
	}
	if taskListenAddr == "" {
		t.Fatal("StartTaskListener returned empty address")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- d.Run(ctx)
	}()

	// Wait for Task 1 live pipe helper to start and emit pre-quiesce pipe output.
	waitForTestFile(t, readyFile, 15*time.Second)
	envBytes := waitForTestFile(t, envDumpFile, 5*time.Second)
	var childEnv map[string]string
	if err := json.Unmarshal(envBytes, &childEnv); err != nil {
		t.Fatalf("decode child env: %v", err)
	}

	// Verify generation-private task port != HealthPort, and WorkerMode did not bind HealthPort.
	_, taskPortStr, err := net.SplitHostPort(taskListenAddr)
	if err != nil {
		t.Fatalf("split taskListenAddr %q: %v", taskListenAddr, err)
	}
	if childEnv["MULTICA_DAEMON_PORT"] != taskPortStr {
		t.Fatalf("child MULTICA_DAEMON_PORT = %q, want generation-private task port %q (HealthPort=%d)",
			childEnv["MULTICA_DAEMON_PORT"], taskPortStr, healthPort)
	}
	if taskPortStr == strconv.Itoa(healthPort) {
		t.Fatalf("generation-private task port %s collided with HealthPort %d", taskPortStr, healthPort)
	}
	healthLn, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", healthPort))
	if err != nil {
		t.Fatalf("WorkerMode unexpectedly bound HealthPort %d: %v", healthPort, err)
	}
	_ = healthLn.Close()

	// Also start a real per-run API Unix socket for Task 1 (retaining per-run API across quiesce).
	apiDir, err := os.MkdirTemp("", "s2api-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(apiDir) })
	runSock, stopRunAPI, err := d.startRunAPI(apiDir, task1ID)
	if err != nil {
		t.Fatalf("startRunAPI: %v", err)
	}
	defer stopRunAPI()

	// Quiesce without cancelling root/task contexts.
	qState, err := d.Quiesce(ctx)
	if err != nil {
		t.Fatalf("Quiesce: %v", err)
	}
	if !qState.Settled || qState.ActiveTasks < 1 || !slices.Contains(qState.HeldTaskIDs, task1ID) {
		t.Fatalf("unexpected QuiesceState: %+v", qState)
	}

	// Verify live pipe helper survived quiesce and can emit new pipe output.
	if err := os.WriteFile(afterFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	sawAfterPipe := false
	for time.Now().Before(deadline) {
		pipeMessagesMu.Lock()
		joined := strings.Join(pipeMessages, "\n")
		pipeMessagesMu.Unlock()
		if strings.Contains(joined, "pipe-after-quiesce") {
			sawAfterPipe = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !sawAfterPipe {
		t.Fatal("did not observe pipe-after-quiesce output after Quiesce")
	}

	// Verify authenticated /repo/checkout, /browser/lease, /environments/* on generation-private task port.
	taskBaseURL := "http://" + taskListenAddr
	authedPost := func(url, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+task1Tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", url, err)
		}
		return resp
	}

	// 1. /repo/checkout on generation-private port
	d.repoCheckoutTasksMu.RLock()
	activeRec, hasTask1 := d.repoCheckoutTasks[task1Tok]
	d.repoCheckoutTasksMu.RUnlock()
	if !hasTask1 {
		t.Fatal("task1 repo checkout token missing after Quiesce")
	}
	checkoutTarget := activeRec.WorkDir
	resp := authedPost(taskBaseURL+"/repo/checkout", fmt.Sprintf(`{"url":%q,"workspace_id":%q,"workdir":%q,"task_id":%q}`, repoURL, wsID, checkoutTarget, task1ID))
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /repo/checkout while quiesced = %d: %s", resp.StatusCode, bodyBytes)
	}

	// Write .multica/environments.toml inside the checked-out workdir so /environments/start exercises a real process.
	var checkoutRes struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(bodyBytes, &checkoutRes); err != nil || checkoutRes.Path == "" {
		t.Fatalf("unexpected checkout response: %s (%v)", bodyBytes, err)
	}
	if err := os.MkdirAll(filepath.Join(checkoutRes.Path, ".multica"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkoutRes.Path, ".multica", "environments.toml"),
		[]byte(fmt.Sprintf("[environments.svc]\nlabel = \"Slice2 svc\"\nstart = %s\nurl = \"\"\n",
			strconv.Quote(fmt.Sprintf("MULTICA_TEST_WORKER_ENV_HELPER=1 exec %q -test.run=^TestWorkerLifecycleHelperProcess$", exe)))), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. /browser/lease on generation-private port
	resp = authedPost(taskBaseURL+"/browser/lease", `{"op":"lease","profile_id":"prof-1"}`)
	bodyBytes, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || browserLeaseHits.Load() != 1 {
		t.Fatalf("POST /browser/lease while quiesced = %d (hits=%d): %s", resp.StatusCode, browserLeaseHits.Load(), bodyBytes)
	}

	// 3. /environments/start, /environments/list, /environments/stop on generation-private port
	resp = authedPost(taskBaseURL+"/environments/start", fmt.Sprintf(`{"name":"svc","dir":%q,"wait":true}`, checkoutRes.Path))
	bodyBytes, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /environments/start while quiesced = %d: %s", resp.StatusCode, bodyBytes)
	}
	resp = authedPost(taskBaseURL+"/environments/list", `{}`)
	bodyBytes, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(bodyBytes), "Slice2 svc") {
		t.Fatalf("POST /environments/list while quiesced = %d: %s", resp.StatusCode, bodyBytes)
	}
	resp = authedPost(taskBaseURL+"/environments/stop", `{"name":"svc"}`)
	bodyBytes, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /environments/stop while quiesced = %d: %s", resp.StatusCode, bodyBytes)
	}

	// 4. Control routes must NOT be exposed on generation-private task port.
	ctrlResp, err := http.Post(taskBaseURL+"/shutdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /shutdown on task port: %v", err)
	}
	ctrlResp.Body.Close()
	if ctrlResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /shutdown on task port = %d, want 404", ctrlResp.StatusCode)
	}

	// 5. Per-run API Unix socket must stay alive while quiesced.
	unixClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", runSock)
		},
	}}
	runResp, err := unixClient.Get("http://run/health")
	if err != nil {
		t.Fatalf("per-run API /health while quiesced: %v", err)
	}
	runResp.Body.Close()
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("per-run API /health status = %d, want 200", runResp.StatusCode)
	}

	// 6. Verify new claims remain paused while quiesced, then resume on Resume.
	allowTask2Claim.Store(true)
	time.Sleep(120 * time.Millisecond)
	if !allowTask2Claim.Load() {
		t.Fatal("task2 was claimed while daemon was quiesced")
	}

	if err := d.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && allowTask2Claim.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	if allowTask2Claim.Load() {
		t.Fatal("task2 was not claimed after Resume")
	}

	// 7. Retire control without cancelling in-flight tasks, let tasks exit cleanly,
	// and verify final cleanup closes task port and revokes tokens + run API.
	// Precondition: the long-running task's token is live, so the revocation
	// check below cannot pass by never having been registered.
	d.repoCheckoutTasksMu.RLock()
	_, task1Live := d.repoCheckoutTasks[task1Tok]
	d.repoCheckoutTasksMu.RUnlock()
	if !task1Live {
		t.Fatal("task1 token must be registered before final cleanup")
	}
	d.RetireControl()
	if err := os.WriteFile(doneFile, []byte("done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopRunAPI()

	select {
	case runErr := <-runErrCh:
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("Daemon.Run exited with unexpected error: %v", runErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Daemon.Run did not exit after RetireControl and final task completion")
	}

	if !task1Completed.Load() || !task2Completed.Load() {
		t.Fatalf("tasks did not complete naturally: task1=%v task2=%v", task1Completed.Load(), task2Completed.Load())
	}

	// Generation-private task listener must be closed.
	if conn, dialErr := net.DialTimeout("tcp", taskListenAddr, 200*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("task listener %s still accepting connections after final cleanup", taskListenAddr)
	}

	// Every task API token must be revoked, not just the first.
	d.repoCheckoutTasksMu.RLock()
	_, task1Registered := d.repoCheckoutTasks[task1Tok]
	_, task2Registered := d.repoCheckoutTasks[task2Tok]
	d.repoCheckoutTasksMu.RUnlock()
	if task1Registered || task2Registered {
		t.Fatalf("task API token still registered after final cleanup: task1=%v task2=%v", task1Registered, task2Registered)
	}

	// Per-run API Unix socket must be gone.
	if _, statErr := os.Stat(runSock); !os.IsNotExist(statErr) {
		t.Fatalf("per-run API socket %s still exists after final cleanup: %v", runSock, statErr)
	}
}

func TestWorkerQuiesceWaitsForSettledClaimBoundaryWithoutCancellingInFlightClaim(t *testing.T) {
	d := New(Config{
		ServerBaseURL:      "http://127.0.0.1:1",
		DaemonID:           "daemon-settled-test",
		WorkspacesRoot:     t.TempDir(),
		MaxConcurrentTasks: 2,
		PollInterval:       15 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	claimEntered := make(chan struct{})
	releaseClaim := make(chan struct{})
	var claimCancelled atomic.Bool
	var claimCalls atomic.Int32
	var taskDispatched atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/tasks/claim" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		n := claimCalls.Add(1)
		if n == 1 {
			close(claimEntered)
			select {
			case <-releaseClaim:
			case <-r.Context().Done():
				claimCancelled.Store(true)
				return
			}
			_ = json.NewEncoder(w).Encode(claimTasksResult{
				Tasks: []*Task{{
					ID:          "task-settled-1",
					WorkspaceID: "ws-1",
					RuntimeID:   "rt-1",
					AgentID:     "agent-1",
					Agent:       &AgentData{ID: "agent-1", Name: "claude"},
				}},
			})
			return
		}
		_, _ = w.Write([]byte(`{"tasks":[]}`))
	}))
	defer srv.Close()

	d.client = NewClient(srv.URL)
	d.workspaces["ws-1"] = newWorkspaceState("ws-1", []string{"rt-1"}, "v1", nil, nil)
	d.runtimeIndex["rt-1"] = Runtime{ID: "rt-1", Name: "claude", Provider: "claude"}
	d.runner = taskRunnerFunc(func(runCtx context.Context, task Task, _ string, _ int, _ *slog.Logger) (TaskResult, error) {
		taskDispatched.Store(true)
		<-runCtx.Done()
		return TaskResult{Status: "completed"}, nil
	})

	controlCtx, controlCancel := context.WithCancel(context.Background())
	defer controlCancel()
	taskCtx, taskCancel := context.WithCancel(context.Background())
	defer taskCancel()

	pollDone := make(chan error, 1)
	go func() {
		pollDone <- d.pollLoopWithTaskContext(controlCtx, taskCtx, make(chan taskWakeup, 4))
	}()

	<-claimEntered

	quiesceDone := make(chan QuiesceState, 1)
	quiesceErr := make(chan error, 1)
	go func() {
		st, err := d.Quiesce(context.Background())
		quiesceDone <- st
		quiesceErr <- err
	}()

	// Quiesce must block until the in-flight claim settles.
	select {
	case st := <-quiesceDone:
		t.Fatalf("Quiesce returned early before in-flight claim settled: %+v", st)
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseClaim)

	select {
	case err := <-quiesceErr:
		if err != nil {
			t.Fatalf("Quiesce error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Quiesce did not complete after in-flight claim settled")
	}
	st := <-quiesceDone
	if !st.Settled || !slices.Contains(st.HeldTaskIDs, "task-settled-1") {
		t.Fatalf("expected settled state holding task-settled-1, got %+v", st)
	}
	if claimCancelled.Load() {
		t.Fatal("Quiesce cancelled the in-flight claim HTTP context")
	}
	if !taskDispatched.Load() && st.ActiveTasks < 1 {
		t.Fatal("in-flight claimed task was not dispatched before Quiesce settled")
	}

	// Ensure no second claim executes while quiesced.
	time.Sleep(80 * time.Millisecond)
	if got := claimCalls.Load(); got != 1 {
		t.Fatalf("claimCalls = %d while quiesced, want 1", got)
	}

	// Ensure taskCtx is still alive and uncancelled.
	if taskCtx.Err() != nil {
		t.Fatalf("taskCtx cancelled during Quiesce: %v", taskCtx.Err())
	}

	controlCancel()
	taskCancel()
	<-pollDone
}
