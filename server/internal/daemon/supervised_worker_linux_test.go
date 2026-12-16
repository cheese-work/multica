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
	"strings"
	"sync"
	"sync/atomic"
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
	// rejectRegister makes every registration fail with a server error.
	rejectRegister atomic.Bool
	// rejected counts registrations refused because of rejectRegister.
	rejected atomic.Int32
	// recovered counts recover-orphans calls, which fail the server's live
	// tasks on the runtime.
	recovered atomic.Int32
	// recoverHold, when set, holds every recover-orphans response open until it
	// is closed.
	recoverHold atomic.Pointer[chan struct{}]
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
		case r.URL.Path == "/api/daemon/register" && s.rejectRegister.Load():
			s.rejected.Add(1)
			http.Error(w, "registration refused", http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/recover-orphans"):
			s.recovered.Add(1)
			if hold := s.recoverHold.Load(); hold != nil {
				select {
				case <-*hold:
				case <-r.Context().Done():
				}
			}
			_, _ = w.Write([]byte(`{}`))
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

// staticConfig is a config loader that always returns cfg.
func staticConfig(cfg Config) func() (Config, error) {
	return func() (Config, error) { return cfg, nil }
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
	return attachedClientTo(t, newBudgetSupervisor(t), gen)
}

func newBudgetSupervisor(t *testing.T) *supervisor.Supervisor {
	t.Helper()
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2})
	if err != nil {
		t.Fatal(err)
	}
	return sup
}

// attachedClientTo is attachedClient for a supervisor that several worker
// generations share.
func attachedClientTo(t *testing.T, sup *supervisor.Supervisor, gen string) *supervisor.ServiceClient {
	t.Helper()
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

// A prepared candidate holds its task listener and nothing else. Activation
// proves it can register, and it still claims nothing until the supervisor has
// committed it and attached the budget.
func TestSupervisedWorkerClaimsNothingUntilCommitted(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-activate")
	srv := newWorkerServer(t)
	w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "gen-a", "sw-activate")), quietLogger())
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
	if srv.registered("gen-a") == 0 {
		t.Fatal("activation returned before the candidate registered")
	}
	time.Sleep(300 * time.Millisecond)
	if n := srv.claimed("gen-a"); n != 0 {
		t.Fatalf("activated but uncommitted candidate claimed %d times", n)
	}

	cb.OnServiceClient(attachedClient(t, "gen-a"))
	waitUntil(t, "first claim after commit", 5*time.Second, func() bool { return srv.claimed("gen-a") > 0 })
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatalf("OnShutdown: %v", err)
	}
}

// Startup recovery fails the server's live tasks on a runtime. A candidate must
// not run it before the supervisor can say no other generation holds tasks, and
// never while one still lives: the incumbent's tasks share the runtime IDs.
func TestSupervisedWorkerDefersOrphanRecoveryUntilOwnershipIsKnown(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-recover")
	for _, tc := range []struct {
		name        string
		peer        bool
		wantRecover bool
	}{
		{"cold start recovers once committed", false, true},
		{"live incumbent is never recovered", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWorkerServer(t)
			sup := newBudgetSupervisor(t)
			if tc.peer {
				peer := attachedClientTo(t, sup, "incumbent")
				if err := peer.PublishOwnership(context.Background(), supervisor.OwnershipFacts{Seq: 1, Complete: true}); err != nil {
					t.Fatal(err)
				}
			}
			w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "shared", "sw-recover")), quietLogger())
			cb := w.Callbacks()
			if _, err := cb.OnPrepared(); err != nil {
				t.Fatal(err)
			}
			if err := cb.OnActivate(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
			if n := srv.recovered.Load(); n != 0 {
				t.Fatalf("candidate recovered orphans %d times before it was committed", n)
			}
			cb.OnServiceClient(attachedClientTo(t, sup, "candidate"))
			waitUntil(t, "claims", 5*time.Second, func() bool { return srv.claimed("shared") > 0 })
			time.Sleep(300 * time.Millisecond)
			if got := srv.recovered.Load() > 0; got != tc.wantRecover {
				t.Fatalf("recovered = %v (%d calls), want %v", got, srv.recovered.Load(), tc.wantRecover)
			}
			if err := cb.OnShutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The deferred recovery fails the server's dispatched and running tasks on the
// runtime, so it must finish before the first claim: a task claimed first would
// be failed by it. Hold the recovery response open and prove no claim happens.
func TestSupervisedWorkerColdStartRecoversBeforeItClaims(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-order")
	srv := newWorkerServer(t)
	hold := make(chan struct{})
	srv.recoverHold.Store(&hold)
	released := false
	release := func() {
		if !released {
			released = true
			close(hold)
		}
	}
	defer release()
	w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "shared", "sw-order")), quietLogger())
	cb := w.Callbacks()
	if _, err := cb.OnPrepared(); err != nil {
		t.Fatal(err)
	}
	if err := cb.OnActivate(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	cb.OnServiceClient(attachedClient(t, "shared"))
	waitUntil(t, "recovery started", 5*time.Second, func() bool { return srv.recovered.Load() > 0 })
	time.Sleep(400 * time.Millisecond)
	if n := srv.claimed("shared"); n != 0 {
		t.Fatalf("claimed %d times while startup recovery was still running", n)
	}
	release()
	waitUntil(t, "claims after recovery", 5*time.Second, func() bool { return srv.claimed("shared") > 0 })
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A candidate whose registration fails must fail activation, so the supervisor
// never commits it, and stopping it must leave the shared runtimes online.
func TestSupervisedWorkerActivationFailsWhenRegistrationFails(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-regfail")
	srv := newWorkerServer(t)
	srv.rejectRegister.Store(true)
	w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "shared", "sw-regfail")), quietLogger())
	cb := w.Callbacks()
	if _, err := cb.OnPrepared(); err != nil {
		t.Fatal(err)
	}
	if err := cb.OnActivate(context.Background(), 1); err == nil {
		t.Fatal("OnActivate succeeded although registration failed")
	}
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatalf("OnShutdown: %v", err)
	}
	if n := srv.claimed("shared"); n != 0 {
		t.Fatalf("failed candidate claimed %d times", n)
	}
	if n := srv.deregistered("shared"); n != 0 {
		t.Fatalf("failed candidate deregistered runtimes it did not own (%d)", n)
	}
}

func TestSupervisedWorkerQuiesceStopsClaimsAndResumeRestartsThem(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-quiesce")
	srv := newWorkerServer(t)
	w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "gen-q", "sw-quiesce")), quietLogger())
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

// Who deregisters on stop is decided by ownership, not by whether claims are
// paused: the active worker does, and so does an incumbent that was only
// quiesced (a maintenance hold). A retired drainer and a candidate that never
// committed must not, because their successor or incumbent owns the runtimes.
func TestSupervisedWorkerShutdownDeregistersOnlyWhenItOwnsTheRuntimes(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-stop")
	for _, tc := range []struct {
		name      string
		commit    bool
		quiesce   bool
		retire    bool
		wantDereg bool
	}{
		{"active", true, false, false, true},
		{"quiesced incumbent without a successor", true, true, false, true},
		{"retired drainer", true, true, true, false},
		{"uncommitted candidate", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWorkerServer(t)
			w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "shared", "sw-stop")), quietLogger())
			cb := w.Callbacks()
			if _, err := cb.OnPrepared(); err != nil {
				t.Fatal(err)
			}
			if err := cb.OnActivate(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
			if tc.commit {
				cb.OnServiceClient(attachedClient(t, "shared"))
				waitUntil(t, "claims", 5*time.Second, func() bool { return srv.claimed("shared") > 0 })
			}
			if tc.quiesce {
				if _, err := cb.OnQuiesce(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.retire {
				cb.OnRetire()
			}
			if err := cb.OnShutdown(context.Background()); err != nil {
				t.Fatalf("OnShutdown: %v", err)
			}
			if got := srv.deregistered("shared") > 0; got != tc.wantDereg {
				t.Fatalf("deregistered = %v, want %v", got, tc.wantDereg)
			}
		})
	}
}

// A retired drainer stops registering and polling at once, before Shutdown, and
// keeps no claim loop alive.
func TestSupervisedWorkerRetireStopsControlLoopsImmediately(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-retire")
	srv := newWorkerServer(t)
	w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "gen-r", "sw-retire")), quietLogger())
	cb := w.Callbacks()
	if _, err := cb.OnPrepared(); err != nil {
		t.Fatal(err)
	}
	if err := cb.OnActivate(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	cb.OnServiceClient(attachedClient(t, "gen-r"))
	waitUntil(t, "claims", 5*time.Second, func() bool { return srv.claimed("gen-r") > 0 })
	if _, err := cb.OnQuiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	cb.OnRetire()
	waitUntil(t, "control loops stop", 5*time.Second, func() bool {
		n := srv.claimed("gen-r")
		time.Sleep(100 * time.Millisecond)
		return srv.claimed("gen-r") == n
	})
	if err := cb.OnResume(context.Background(), 2); err == nil {
		t.Fatal("a retired drainer resumed claiming")
	}
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if srv.deregistered("gen-r") != 0 {
		t.Fatal("retired drainer deregistered runtimes")
	}
}

// Legacy self-reload and release polling are off in a supervised worker, and
// the daemon ending without a stop request ends the worker.
func TestSupervisedWorkerLegacyReloadOffAndUnexpectedExitIsReported(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	writeProfileToken(t, "sw-life")
	srv := newWorkerServer(t)
	cfg := workerTestConfig(t, srv.URL, "gen-l", "sw-life")
	cfg.AutoUpdateEnabled = true
	cfg.AutoReloadEnabled = true
	w := NewSupervisedWorker(staticConfig(cfg), quietLogger())
	failed := make(chan error, 1)
	w.onRunFailed = func(err error) { failed <- err }
	cb := w.Callbacks()
	if _, err := cb.OnPrepared(); err != nil {
		t.Fatal(err)
	}
	if w.daemon().cfg.AutoUpdateEnabled || w.daemon().cfg.AutoReloadEnabled {
		t.Fatal("supervised worker kept legacy update or self-reload on")
	}
	if err := cb.OnActivate(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	cb.OnServiceClient(attachedClient(t, "gen-l"))
	waitUntil(t, "claims", 5*time.Second, func() bool { return srv.claimed("gen-l") > 0 })

	// What triggerRestart does: cancel the daemon's own context.
	w.daemon().cancelFunc()
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("daemon exit without a stop request was not reported")
	}
	if err := cb.OnShutdown(context.Background()); err != nil {
		t.Fatalf("OnShutdown: %v", err)
	}
}

func TestSupervisedWorkerPrepareFailsClosedWithoutCredentials(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	srv := newWorkerServer(t)
	w := NewSupervisedWorker(staticConfig(workerTestConfig(t, srv.URL, "gen-x", "sw-nocreds")), quietLogger())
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
	w := NewSupervisedWorker(staticConfig(Config{}), quietLogger())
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
	load := func() (Config, error) {
		cfg := workerTestConfig(t, os.Getenv("SUPERVISED_WORKER_SERVER"), os.Getenv("SUPERVISED_WORKER_ID"), "sw-real")
		cfg.WorkspacesRoot = os.Getenv("SUPERVISED_WORKER_ROOT")
		return cfg, nil
	}
	err := RunSupervisedWorker(context.Background(), os.Getenv, load, quietLogger())
	if err != nil && !errors.Is(err, supervisor.ErrSupervisorLost) {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}

type realWorkers struct {
	t      *testing.T
	srv    *workerServer
	sup    *supervisor.Supervisor
	exe    string
	digest string
	stop   func()
}

// startRealWorkers runs a supervisor whose first generation is a real worker
// process, labelled id at the fake control plane, and waits for it to be active.
func startRealWorkers(t *testing.T, id string) *realWorkers {
	t.Helper()
	home := t.TempDir()
	redirectTestHome(t, home)
	writeProfileToken(t, "sw-real")
	srv := newWorkerServer(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bid, err := supervisor.VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatal(err)
	}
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
		ExpectedHash: bid.Digest,
		WorkerArgs:   []string{"-test.run=^TestSupervisedWorkerHelperMain$"},
		WorkerEnv: []string{
			"SUPERVISED_WORKER_HELPER=1",
			"SUPERVISED_WORKER_HOME=" + home,
			"SUPERVISED_WORKER_SERVER=" + srv.URL,
			"SUPERVISED_WORKER_ROOT=" + filepath.Join(t.TempDir(), "workspaces"),
			"SUPERVISED_WORKER_ID=" + id,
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
		case <-time.After(30 * time.Second):
			t.Error("supervisor did not stop")
		}
	}
	t.Cleanup(stop)
	waitUntil(t, "first generation active", 20*time.Second, func() bool { return sup.Snapshot().State == supervisor.StateActive })
	waitUntil(t, "first generation claims", 10*time.Second, func() bool { return srv.claimed(id) > 0 })
	return &realWorkers{t: t, srv: srv, sup: sup, exe: exe, digest: bid.Digest, stop: stop}
}

func (r *realWorkers) handoverTo(id string) supervisor.HandoverReceipt {
	r.t.Helper()
	n := len(r.sup.Snapshot().Handovers)
	if err := r.sup.RequestHandover(supervisor.Target{
		WorkerBinary: r.exe,
		ExpectedHash: r.digest,
		WorkerEnv:    []string{"SUPERVISED_WORKER_ID=" + id},
	}); err != nil {
		r.t.Fatalf("RequestHandover: %v", err)
	}
	waitUntil(r.t, "handover receipt", 40*time.Second, func() bool { return len(r.sup.Snapshot().Handovers) > n })
	return r.sup.Snapshot().Handovers[n]
}

// The CHE-11948 handover transaction starts a real worker process, hands over to
// a second one and stops both. The first stops claiming when it is quiesced,
// the second claims only once active, and the drainer never deregisters.
func TestSupervisedWorkerRealProcessHandover(t *testing.T) {
	r := startRealWorkers(t, "gen-1")
	if n := r.srv.claimed("gen-2"); n != 0 {
		t.Fatalf("second generation claimed %d times before it exists", n)
	}
	rec := r.handoverTo("gen-2")
	if rec.Outcome != supervisor.HandoverCompleted {
		t.Fatalf("handover outcome = %s (%s), want completed", rec.Outcome, rec.Reason)
	}
	waitUntil(t, "second generation claims", 10*time.Second, func() bool { return r.srv.claimed("gen-2") > 0 })
	first := r.srv.claimed("gen-1")
	time.Sleep(300 * time.Millisecond)
	if after := r.srv.claimed("gen-1"); after != first {
		t.Fatalf("drained first generation kept claiming (%d -> %d)", first, after)
	}
	waitUntil(t, "drainer retired", 20*time.Second, func() bool { return r.sup.Snapshot().Drainer == nil })

	r.stop()
	waitUntil(t, "active worker deregistered", 5*time.Second, func() bool { return r.srv.deregistered("gen-2") > 0 })
	if n := r.srv.deregistered("gen-1"); n != 0 {
		t.Fatalf("drained generation deregistered runtimes it no longer owns (%d)", n)
	}
}

// Both generations are the same daemon identity, as in production: the runtimes
// are shared, so a drainer stopping must leave them online until the active
// worker stops.
func TestSupervisedWorkerRealProcessDrainerLeavesSharedRuntimesOnline(t *testing.T) {
	r := startRealWorkers(t, "shared")
	rec := r.handoverTo("shared")
	if rec.Outcome != supervisor.HandoverCompleted {
		t.Fatalf("handover outcome = %s (%s), want completed", rec.Outcome, rec.Reason)
	}
	waitUntil(t, "drainer retired", 20*time.Second, func() bool { return r.sup.Snapshot().Drainer == nil })
	if n := r.srv.deregistered("shared"); n != 0 {
		t.Fatalf("drainer shutdown deregistered the shared runtimes (%d)", n)
	}
	r.stop()
	waitUntil(t, "active worker deregistered", 5*time.Second, func() bool { return r.srv.deregistered("shared") > 0 })
}

// A candidate whose registration fails never commits: the supervisor rolls back,
// the incumbent keeps claiming, and the shared runtimes stay online.
func TestSupervisedWorkerRealProcessFailedCandidateRollsBack(t *testing.T) {
	r := startRealWorkers(t, "shared")
	incumbent := r.sup.Snapshot().ActiveWorker.GenerationID
	r.srv.rejectRegister.Store(true)
	rec := r.handoverTo("shared")
	// Rolled back, not aborted at prepare: the candidate got as far as
	// activation and its registration was refused by the server.
	if rec.Outcome != supervisor.HandoverRolledBack {
		t.Fatalf("handover outcome = %s (%s), want rolled_back", rec.Outcome, rec.Reason)
	}
	if n := r.srv.rejected.Load(); n == 0 {
		t.Fatal("the candidate's registration was never attempted and refused")
	}
	r.srv.rejectRegister.Store(false)
	snap := r.sup.Snapshot()
	if snap.State != supervisor.StateActive || snap.ActiveWorker == nil || snap.ActiveWorker.GenerationID != incumbent {
		t.Fatalf("incumbent not active after a failed candidate: %+v", snap)
	}
	waitUntil(t, "incumbent resumed", 20*time.Second, func() bool { return len(r.sup.Snapshot().Handovers) > 0 })
	before := r.srv.claimed("shared")
	waitUntil(t, "incumbent claims again", 10*time.Second, func() bool { return r.srv.claimed("shared") > before })
	if n := r.srv.deregistered("shared"); n != 0 {
		t.Fatalf("failed candidate deregistered the incumbent's runtimes (%d)", n)
	}
}
