//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// workerServer is a fake control plane that records which daemon generation
// registered, claimed and deregistered. Each generation is a distinct DaemonID,
// so its runtime ID is "rt-<daemon id>" and a claim names the generation that
// sent it.
type workerServer struct {
	*httptest.Server
	mu       sync.Mutex
	register map[string]int // daemon id -> registrations
	claims   map[string]int // daemon id -> claim polls
	dereg    map[string]int // runtime id -> deregistrations
}

func newWorkerServer(t *testing.T) *workerServer {
	t.Helper()
	s := &workerServer{register: map[string]int{}, claims: map[string]int{}, dereg: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		id, _ := req["daemon_id"].(string)
		switch {
		case r.URL.Path == "/api/daemon/workspaces":
			_ = json.NewEncoder(w).Encode([]WorkspaceInfo{{ID: "ws-1", Name: "ws"}})
		case r.URL.Path == "/api/daemon/workspaces/ws-1/repos":
			_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{WorkspaceID: "ws-1", ReposVersion: "v1"})
		case r.URL.Path == "/api/daemon/workspaces/ws-1/runtime-profiles":
			_ = json.NewEncoder(w).Encode(RuntimeProfilesResponse{WorkspaceID: "ws-1"})
		case r.URL.Path == "/api/daemon/register":
			s.mu.Lock()
			s.register[id]++
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(RegisterResponse{
				Runtimes: []Runtime{{ID: "rt-" + id, Name: "claude", Provider: "claude", Status: "online"}},
			})
		case r.URL.Path == "/api/daemon/deregister":
			var ids []string
			if raw, ok := req["runtime_ids"].([]any); ok {
				for _, v := range raw {
					ids = append(ids, v.(string))
				}
			}
			s.mu.Lock()
			for _, rid := range ids {
				s.dereg[rid]++
			}
			s.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/api/daemon/tasks/claim":
			s.mu.Lock()
			s.claims[id]++
			s.mu.Unlock()
			_, _ = w.Write([]byte(`{"tasks":[]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *workerServer) registered(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.register[id]
}

func (s *workerServer) claimed(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claims[id]
}

func (s *workerServer) deregistered(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dereg["rt-"+id]
}

func waitUntil(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// workerTestConfig is a worker configuration against the fake control plane
// whose agent CLI is a shell script that only answers --version.
func workerTestConfig(t *testing.T, serverURL, daemonID, profile string) Config {
	t.Helper()
	agentPath := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\necho '2.1.100 (Claude Code)'\n"
	if err := os.WriteFile(agentPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return Config{
		ServerBaseURL:      serverURL,
		DaemonID:           daemonID,
		DeviceName:         "worker-test",
		CLIVersion:         "worker-test",
		Profile:            profile,
		WorkspacesRoot:     filepath.Join(t.TempDir(), "workspaces"),
		MaxConcurrentTasks: 2,
		PollInterval:       20 * time.Millisecond,
		HeartbeatInterval:  time.Hour,
		Agents:             map[string]AgentEntry{"claude": {Path: agentPath}},
	}
}

func writeProfileToken(t *testing.T, profile string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".multica", "profiles", profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"token":"pat_worker_test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// attachedClient serves the supervisor side of one worker budget channel and
// returns the worker side of it.
func attachedClient(t *testing.T, gen string) *supervisor.ServiceClient {
	t.Helper()
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2})
	if err != nil {
		t.Fatal(err)
	}
	parent, child, err := supervisor.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { defer close(served); _ = sup.ServeWorkerBudget(ctx, gen, 1, parent) }()
	client := supervisor.NewServiceClient(child, gen, 1)
	client.Start()
	t.Cleanup(func() { client.Close(); cancel(); <-served })
	return client
}

// A prepared candidate holds its task listener and nothing else: no
// registration, no claim, until the supervisor activates it.
func TestSupervisedWorkerClaimsNothingUntilActivated(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-activate")
	srv := newWorkerServer(t)
	w := NewSupervisedWorker(workerTestConfig(t, srv.URL, "gen-a", "sw-activate"), quietLogger())
	cb := w.Callbacks()

	info, err := cb.OnPrepared()
	if err != nil {
		t.Fatalf("OnPrepared: %v", err)
	}
	if !info.Ready || info.TaskListenAddr == "" {
		t.Fatalf("PreparedInfo = %+v, want ready with a task listener", info)
	}
	time.Sleep(300 * time.Millisecond)
	if n := srv.registered("gen-a") + srv.claimed("gen-a"); n != 0 {
		t.Fatalf("prepared candidate talked to the control plane %d times before activation", n)
	}

	if err := cb.OnActivate(context.Background(), 1); err != nil {
		t.Fatalf("OnActivate: %v", err)
	}
	cb.OnServiceClient(attachedClient(t, "gen-a"))
	waitUntil(t, "first claim after activation", 5*time.Second, func() bool { return srv.claimed("gen-a") > 0 })
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatalf("OnShutdown: %v", err)
	}
}

func TestSupervisedWorkerQuiesceStopsClaimsAndResumeRestartsThem(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-quiesce")
	srv := newWorkerServer(t)
	w := NewSupervisedWorker(workerTestConfig(t, srv.URL, "gen-q", "sw-quiesce"), quietLogger())
	cb := w.Callbacks()
	info, err := cb.OnPrepared()
	if err != nil {
		t.Fatal(err)
	}
	if err := cb.OnActivate(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	cb.OnServiceClient(attachedClient(t, "gen-q"))
	waitUntil(t, "claims", 5*time.Second, func() bool { return srv.claimed("gen-q") > 0 })

	q, err := cb.OnQuiesce(context.Background())
	if err != nil {
		t.Fatalf("OnQuiesce: %v", err)
	}
	if !q.Settled || q.TaskListenAddr != info.TaskListenAddr {
		t.Fatalf("quiesced = %+v, want settled on listener %q", q, info.TaskListenAddr)
	}
	before := srv.claimed("gen-q")
	time.Sleep(300 * time.Millisecond)
	if after := srv.claimed("gen-q"); after != before {
		t.Fatalf("quiesced worker claimed %d more times", after-before)
	}

	if err := cb.OnResume(context.Background(), 2); err != nil {
		t.Fatalf("OnResume: %v", err)
	}
	waitUntil(t, "claims after resume", 5*time.Second, func() bool { return srv.claimed("gen-q") > before })
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The active worker deregisters its runtimes on stop. A drainer, which the
// successor already registered over, must leave them online.
func TestSupervisedWorkerShutdownDeregistersOnlyWhenActive(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-stop")
	run := func(id string, drainer bool) *workerServer {
		srv := newWorkerServer(t)
		w := NewSupervisedWorker(workerTestConfig(t, srv.URL, id, "sw-stop"), quietLogger())
		cb := w.Callbacks()
		if _, err := cb.OnPrepared(); err != nil {
			t.Fatal(err)
		}
		if err := cb.OnActivate(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
		cb.OnServiceClient(attachedClient(t, id))
		waitUntil(t, "registration", 5*time.Second, func() bool { return srv.claimed(id) > 0 })
		if drainer {
			if _, err := cb.OnQuiesce(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if err := cb.OnShutdown(context.Background()); err != nil {
			t.Fatalf("OnShutdown(%s): %v", id, err)
		}
		return srv
	}
	if srv := run("active", false); srv.deregistered("active") == 0 {
		t.Fatal("stopping the active worker left its runtimes online")
	}
	if srv := run("drainer", true); srv.deregistered("drainer") != 0 {
		t.Fatal("stopping a drainer deregistered runtimes its successor owns")
	}
}

func TestSupervisedWorkerPrepareFailsClosedWithoutCredentials(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	srv := newWorkerServer(t)
	w := NewSupervisedWorker(workerTestConfig(t, srv.URL, "gen-x", "sw-nocreds"), quietLogger())
	cb := w.Callbacks()
	if _, err := cb.OnPrepared(); err == nil {
		t.Fatal("OnPrepared succeeded without credentials")
	}
	if w.daemon() != nil {
		t.Fatal("failed prepare left a daemon behind")
	}
	// Shutdown of a never-activated worker is a clean no-op.
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatalf("OnShutdown after failed prepare: %v", err)
	}
}

func TestSupervisedWorkerActivateBeforePrepareIsRefused(t *testing.T) {
	w := NewSupervisedWorker(Config{}, quietLogger())
	if err := w.Callbacks().OnActivate(context.Background(), 1); err == nil {
		t.Fatal("OnActivate succeeded before OnPrepared")
	}
}

// TestSupervisedWorkerHelperMain is the real worker process the supervisor
// starts. It does nothing in a normal test run.
func TestSupervisedWorkerHelperMain(t *testing.T) {
	if os.Getenv("SUPERVISED_WORKER_HELPER") != "1" {
		return
	}
	// TestMain isolated HOME for this process; the parent's holds the token.
	redirectTestHome(t, os.Getenv("SUPERVISED_WORKER_HOME"))
	cfg := workerTestConfig(t, os.Getenv("SUPERVISED_WORKER_SERVER"), os.Getenv("SUPERVISED_WORKER_ID"), "sw-real")
	cfg.WorkspacesRoot = os.Getenv("SUPERVISED_WORKER_ROOT")
	err := RunSupervisedWorker(context.Background(), os.Getenv, cfg, quietLogger())
	if err != nil && !errors.Is(err, supervisor.ErrSupervisorLost) {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}

// The CHE-11948 handover transaction starts a real worker process, hands over
// to a second one and stops both. The first stops claiming when it is
// quiesced, the second claims only once active, and stopping the supervisor
// leaves nothing running.
func TestSupervisedWorkerRealProcessHandover(t *testing.T) {
	home := t.TempDir()
	redirectTestHome(t, home)
	writeProfileToken(t, "sw-real")
	srv := newWorkerServer(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	id, err := supervisor.VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "workspaces")
	workerLog := filepath.Join(t.TempDir(), "workers.log")
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := os.ReadFile(workerLog)
			t.Logf("worker output:\n%s", out)
		}
	})
	sup, err := supervisor.New(supervisor.Config{
		StateDir:     t.TempDir(),
		WorkerBinary: exe,
		ExpectedHash: id.Digest,
		WorkerArgs:   []string{"-test.run=^TestSupervisedWorkerHelperMain$"},
		WorkerEnv: []string{
			"SUPERVISED_WORKER_HELPER=1",
			"SUPERVISED_WORKER_HOME=" + home,
			"SUPERVISED_WORKER_SERVER=" + srv.URL,
			"SUPERVISED_WORKER_ROOT=" + root,
			"SUPERVISED_WORKER_ID=gen-1",
		},
		MaxConcurrentTasks: 2,
		AttemptTimeout:     20 * time.Second,
		LogPath:            workerLog,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("supervisor stop: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("supervisor did not stop")
		}
	}
	defer stop()

	waitUntil(t, "first generation active", 20*time.Second, func() bool { return sup.Snapshot().State == supervisor.StateActive })
	waitUntil(t, "first generation claims", 10*time.Second, func() bool { return srv.claimed("gen-1") > 0 })
	if n := srv.claimed("gen-2"); n != 0 {
		t.Fatalf("second generation claimed %d times before it exists", n)
	}

	if err := sup.RequestHandover(supervisor.Target{
		WorkerBinary: exe,
		ExpectedHash: id.Digest,
		WorkerEnv:    []string{"SUPERVISED_WORKER_ID=gen-2"},
	}); err != nil {
		t.Fatalf("RequestHandover: %v", err)
	}
	waitUntil(t, "handover receipt", 30*time.Second, func() bool { return len(sup.Snapshot().Handovers) > 0 })
	rec := sup.Snapshot().Handovers[0]
	if rec.Outcome != supervisor.HandoverCompleted {
		t.Fatalf("handover outcome = %s (%s), want completed", rec.Outcome, rec.Reason)
	}
	waitUntil(t, "second generation claims", 10*time.Second, func() bool { return srv.claimed("gen-2") > 0 })
	first := srv.claimed("gen-1")
	time.Sleep(300 * time.Millisecond)
	if after := srv.claimed("gen-1"); after != first {
		t.Fatalf("drained first generation kept claiming (%d -> %d)", first, after)
	}

	stop()
	waitUntil(t, "active worker deregistered", 5*time.Second, func() bool { return srv.deregistered("gen-2") > 0 })
	if n := srv.deregistered("gen-1"); n != 0 {
		t.Fatalf("drained generation deregistered runtimes it no longer owns (%d)", n)
	}
}
