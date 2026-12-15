//go:build linux

package daemon

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/localenv"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// The scenarios below reuse the seam tests with the worker calling production
// entry points (reportTerminalTask and the environment HTTP handlers) instead
// of the supervisor client directly.

func TestProductionWorkerReportAckLossRetry(t *testing.T) {
	t.Setenv("MULTICA_SINGLETON_TEST_PRODUCTION", "1")
	TestSingletonReportRetryAfterLostEnqueueAck(t)
}

func TestProductionWorkerReportDurableAckAcrossGenerations(t *testing.T) {
	t.Setenv("MULTICA_SINGLETON_TEST_PRODUCTION", "1")
	TestSingletonReportRetryAcrossWorkerProcesses(t)
}

func TestProductionWorkerReportRejectionCompensation(t *testing.T) {
	t.Setenv("MULTICA_SINGLETON_TEST_PRODUCTION", "1")
	TestSingletonReportRejectionCompensationAfterWorkerExit(t)
}

func TestProductionWorkerEnvironmentTTLAndTaskAuthAcrossGenerations(t *testing.T) {
	t.Setenv("SINGLETON_ENV_PRODUCTION", "1")
	TestSingletonEnvironmentAcrossWorkerExit(t)
}

func TestSupervisedWorkerStartsNoDataLoops(t *testing.T) {
	root := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := supervisor.NewServiceClient(nil, "generation-1", 1)
	worker := New(Config{WorkerMode: true, BudgetClient: client, WorkspacesRoot: root}, log)
	if loops := worker.dataLoops(); len(loops) != 0 {
		t.Fatalf("supervised worker owns %d data loops", len(loops))
	}
	standalone := New(Config{WorkspacesRoot: root}, log)
	if loops := standalone.dataLoops(); len(loops) != 3 {
		t.Fatalf("standalone daemon owns %d data loops, want 3", len(loops))
	}
	local := New(Config{WorkerMode: true, WorkspacesRoot: root}, log)
	if loops := local.dataLoops(); len(loops) != 3 {
		t.Fatalf("worker without supervisor owns %d data loops, want 3", len(loops))
	}
}

// TestProductionWorkerLoopsWorker runs the loop starter a worker uses.
func TestProductionWorkerLoopsWorker(t *testing.T) {
	if os.Getenv("PRODUCTION_LOOPS_WORKER") != "1" {
		return
	}
	client := supervisor.NewServiceClient(os.NewFile(3, "supervisor"), os.Getenv("PRODUCTION_LOOPS_GEN"), 1)
	client.Start()
	defer client.Close()
	d := New(Config{
		WorkerMode: true, BudgetClient: client, WorkspacesRoot: os.Getenv("PRODUCTION_LOOPS_ROOT"),
		ServerBaseURL: os.Getenv("PRODUCTION_LOOPS_SERVER"), DaemonID: "singleton-test",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if path := os.Getenv("PRODUCTION_TICK_FILE"); path != "" {
		d.environments.onTick = func() {
			if err := os.WriteFile(path, []byte("tick"), 0o600); err != nil {
				panic(err)
			}
		}
	}
	d.startDataLoops(ctx)
	if err := os.WriteFile(os.Getenv("PRODUCTION_LOOPS_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	if release := os.Getenv("PRODUCTION_TICK_RELEASE"); release != "" {
		deadline := time.Now().Add(20 * time.Second)
		for {
			if _, err := os.Stat(release); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("worker release timed out")
			}
			time.Sleep(20 * time.Millisecond)
		}
	} else {
		time.Sleep(1500 * time.Millisecond)
	}
}

// Two overlapping worker generations must not replay the supervisor's queue:
// the supervisor delivers a pending report exactly once.
func TestProductionOverlappingWorkersLeaveOneReportWriter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	var arrivals atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/tasks/task-1/complete" {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		arrivals.Add(1)
		<-release
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	defer close(release)
	cfg := Config{WorkspacesRoot: root, ServerBaseURL: server.URL, DaemonID: "singleton-test"}
	seed := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := seed.terminalReports.enqueue(terminalTaskReport{kind: terminalTaskReportComplete, taskID: "task-1", output: "result"}); err != nil {
		t.Fatal(err)
	}
	owner := NewSupervisorDataServices(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	stop, err := owner.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2, ServiceHandler: owner.Handle})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, gen := range []string{"generation-1", "generation-2"} {
		parent, child, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() { served <- sup.ServeWorkerBudget(ctx, gen, 1, parent) }()
		t.Cleanup(func() { cancel(); parent.Close(); <-served })
		cmd := exec.Command(os.Args[0], "-test.run=^TestProductionWorkerLoopsWorker$")
		cmd.Env = append(os.Environ(), "PRODUCTION_LOOPS_WORKER=1", "PRODUCTION_LOOPS_GEN="+gen, "PRODUCTION_LOOPS_ROOT="+root,
			"PRODUCTION_LOOPS_SERVER="+server.URL, "PRODUCTION_LOOPS_READY="+filepath.Join(root, "ready-"+gen))
		cmd.ExtraFiles = []*os.File{child}
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		child.Close()
		t.Cleanup(func() { _ = cmd.Wait() })
	}
	time.Sleep(2500 * time.Millisecond)
	if got := arrivals.Load(); got != 1 {
		t.Fatalf("pending report deliveries = %d, want exactly one from the supervisor", got)
	}
}

// TestProductionTrackWorker tracks one task root, then releases it or exits.
func TestProductionTrackWorker(t *testing.T) {
	if os.Getenv("PRODUCTION_TRACK_WORKER") != "1" {
		return
	}
	gen := os.Getenv("PRODUCTION_TRACK_GEN")
	client := supervisor.NewServiceClient(os.NewFile(3, "supervisor"), gen, 1)
	client.Start()
	defer client.Close()
	root := os.Getenv("PRODUCTION_TRACK_ROOT")
	d := New(Config{WorkerMode: true, BudgetClient: client, WorkspacesRoot: root}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	release := d.trackEnvironmentTask(filepath.Join(root, gen), localenv.Task{TaskID: "task-" + gen, IssueID: "issue", WorkspaceID: "workspace"})
	if err := os.WriteFile(os.Getenv("PRODUCTION_TRACK_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(os.Getenv("PRODUCTION_TRACK_RELEASE")); err == nil {
			release()
			return
		}
		if _, err := os.Stat(os.Getenv("PRODUCTION_TRACK_EXIT")); err == nil {
			return // exit without releasing, as a crashed generation would
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("track worker was never told to finish")
}

func trackedTaskIDs(s *supervisorEnvironmentService) map[string]bool {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	out := make(map[string]bool)
	for _, task := range s.service.tasks {
		out[task.TaskID] = true
	}
	return out
}

func waitTracked(t *testing.T, s *supervisorEnvironmentService, want map[string]bool, why string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := trackedTaskIDs(s)
		if len(got) == len(want) {
			match := true
			for id := range want {
				match = match && got[id]
			}
			if match {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: supervisor tracks %v, want %v", why, got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Overlapping generations register their tasks with the one supervisor-owned
// registry; a released task and an exited generation both leave it.
func TestProductionTaskTrackingAcrossOverlappingGenerations(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer server.Close()
	owner := NewSupervisorDataServices(Config{WorkspacesRoot: root, ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	stop, err := owner.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, gen := range []string{"old", "new"} {
		if err := os.MkdirAll(filepath.Join(root, gen), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2,
		ServiceHandler: owner.Handle, ServiceGenerationDone: owner.GenerationDone})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	control := t.TempDir()
	start := func(gen string) *exec.Cmd {
		parent, child, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() { served <- sup.ServeWorkerBudget(ctx, gen, 1, parent) }()
		t.Cleanup(func() { cancel(); parent.Close(); <-served })
		cmd := exec.Command(os.Args[0], "-test.run=^TestProductionTrackWorker$")
		cmd.Env = append(os.Environ(), "PRODUCTION_TRACK_WORKER=1", "PRODUCTION_TRACK_GEN="+gen, "PRODUCTION_TRACK_ROOT="+root,
			"PRODUCTION_TRACK_READY="+filepath.Join(control, "ready-"+gen), "PRODUCTION_TRACK_RELEASE="+filepath.Join(control, "release-"+gen),
			"PRODUCTION_TRACK_EXIT="+filepath.Join(control, "exit-"+gen))
		cmd.ExtraFiles = []*os.File{child}
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		child.Close()
		return cmd
	}
	touch := func(name string) {
		if err := os.WriteFile(filepath.Join(control, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldCmd, newCmd := start("old"), start("new")
	waitTracked(t, owner.environments, map[string]bool{"task-old": true, "task-new": true}, "both generations running")
	if task, ok := owner.environments.service.resolve(filepath.Join(root, "new", "workdir")); !ok || task.TaskID != "task-new" {
		t.Fatalf("supervisor cannot attribute the new generation's directory: %+v %v", task, ok)
	}
	touch("release-old")
	if err := oldCmd.Wait(); err != nil {
		t.Fatalf("old generation: %v", err)
	}
	waitTracked(t, owner.environments, map[string]bool{"task-new": true}, "after old generation released its task")
	touch("exit-new")
	if err := newCmd.Wait(); err != nil {
		t.Fatalf("new generation: %v", err)
	}
	waitTracked(t, owner.environments, map[string]bool{}, "after new generation exited without releasing")
}

// TestProductionDeclaredWorker reports declared environments and asks for a
// command claim through the supervised worker's production entry points.
func TestProductionDeclaredWorker(t *testing.T) {
	if os.Getenv("PRODUCTION_DECLARED_WORKER") != "1" {
		return
	}
	client := supervisor.NewServiceClient(os.NewFile(3, "supervisor"), "generation-1", 1)
	client.Start()
	defer client.Close()
	root := os.Getenv("PRODUCTION_DECLARED_ROOT")
	d := New(Config{WorkerMode: true, BudgetClient: client, WorkspacesRoot: root, ServerBaseURL: "http://127.0.0.1:1"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.reportDeclaredEnvironments(context.Background(), "task-1", filepath.Join(root, "env"))
	d.claimEnvironmentCommands(context.Background(), "runtime-1")
}

func TestProductionDeclaredEnvironmentsAndCommandClaimsUseSupervisor(t *testing.T) {
	root := t.TempDir()
	declare := filepath.Join(root, "env", "workdir", ".multica")
	if err := os.MkdirAll(declare, 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[environments.web]\nstart = \"exec /bin/sleep 1\"\n"
	if err := os.WriteFile(filepath.Join(declare, "environments.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer server.Close()
	owner := NewSupervisorDataServices(Config{WorkspacesRoot: root, ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctl := &claimCountingController{fakeEnvironmentController: fakeEnvironmentController{
		results: map[string]EnvironmentCommandResult{}, declared: map[string][]localenv.Declared{}}}
	owner.daemon.environments.client = ctl
	stop, err := owner.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2, ServiceHandler: owner.Handle})
	if err != nil {
		t.Fatal(err)
	}
	parent, child, err := supervisor.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- sup.ServeWorkerBudget(ctx, "generation-1", 1, parent) }()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProductionDeclaredWorker$")
	cmd.Env = append(os.Environ(), "PRODUCTION_DECLARED_WORKER=1", "PRODUCTION_DECLARED_ROOT="+root)
	cmd.ExtraFiles = []*os.File{child}
	output, runErr := cmd.CombinedOutput()
	child.Close()
	cancel()
	parent.Close()
	<-served
	if runErr != nil {
		t.Fatalf("worker: %v: %s", runErr, output)
	}
	ctl.fakeEnvironmentController.mu.Lock()
	declared := len(ctl.declared["task-1"])
	ctl.fakeEnvironmentController.mu.Unlock()
	if declared != 1 {
		t.Fatalf("supervisor did not report the declared environments: %v", ctl.declared)
	}
	deadline := time.Now().Add(10 * time.Second)
	for ctl.claims.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("supervisor command claims for runtime-1 = %d, want 1", ctl.claims.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type claimCountingController struct {
	fakeEnvironmentController
	claims atomic.Int32
}

func (c *claimCountingController) ClaimEnvironmentCommands(ctx context.Context, runtimeID string) ([]EnvironmentCommand, error) {
	if runtimeID == "runtime-1" {
		c.claims.Add(1)
	}
	return c.fakeEnvironmentController.ClaimEnvironmentCommands(ctx, runtimeID)
}

// Real worker processes overlap while the production supervisor loop executes Tick.
func TestProductionOverlappingWorkersLeaveOneEnvironmentTickOwner(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer server.Close()
	owner := NewSupervisorDataServices(Config{WorkspacesRoot: root, ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var ticks atomic.Int32
	owner.daemon.environments.onTick = func() { ticks.Add(1) }
	stop, err := owner.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var workers []*exec.Cmd
	for _, gen := range []string{"old", "new"} {
		parent, child, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { parent.Close() })
		cmd := exec.Command(os.Args[0], "-test.run=^TestProductionWorkerLoopsWorker$")
		cmd.Env = append(os.Environ(), "PRODUCTION_LOOPS_WORKER=1", "PRODUCTION_LOOPS_GEN="+gen, "PRODUCTION_LOOPS_ROOT="+root,
			"PRODUCTION_LOOPS_SERVER="+server.URL, "PRODUCTION_LOOPS_READY="+filepath.Join(root, "ready-"+gen), "PRODUCTION_TICK_FILE="+filepath.Join(root, "tick-"+gen), "PRODUCTION_TICK_RELEASE="+filepath.Join(root, "release"))
		cmd.ExtraFiles = []*os.File{child}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		child.Close()
		workers = append(workers, cmd)
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, oldErr := os.Stat(filepath.Join(root, "ready-old"))
		_, newErr := os.Stat(filepath.Join(root, "ready-new"))
		if oldErr == nil && newErr == nil && ticks.Load() > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("workers or supervisor Tick did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	before := ticks.Load()
	owner.daemon.environments.nudge()
	for ticks.Load() == before {
		if time.Now().After(deadline) {
			t.Fatal("supervisor did not Tick during worker overlap")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(root, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range workers {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	for _, gen := range []string{"old", "new"} {
		if _, err := os.Stat(filepath.Join(root, "tick-"+gen)); !os.IsNotExist(err) {
			t.Fatalf("worker %s ran Tick: %v", gen, err)
		}
	}
	if got := ticks.Load(); got != before+1 {
		t.Fatalf("supervisor Ticks after nudge = %d, want %d", got, before+1)
	}
}
