//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// TestSingletonReportWorker is invoked as a separate worker by the test below.
func TestSingletonReportWorker(t *testing.T) {
	if os.Getenv("MULTICA_SINGLETON_TEST_WORKER") != "1" {
		return
	}
	sock := os.NewFile(3, "supervisor-socket")
	client := supervisor.NewServiceClient(sock, os.Getenv("MULTICA_SINGLETON_TEST_GEN"), 1)
	client.Start()
	defer client.Close()
	d := New(Config{
		WorkerMode: true, BudgetClient: client,
		WorkspacesRoot: os.Getenv("MULTICA_SINGLETON_TEST_ROOT"),
		ServerBaseURL:  os.Getenv("MULTICA_SINGLETON_TEST_SERVER"),
		DaemonID:       "singleton-test",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := os.WriteFile(os.Getenv("MULTICA_SINGLETON_TEST_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	report := terminalTaskReport{
		kind: terminalTaskReportComplete, taskID: "task-1", output: "original result",
	}
	send := d.enqueueSupervisorReport
	if os.Getenv("MULTICA_SINGLETON_TEST_PRODUCTION") == "1" {
		// The path a supervised worker takes when a task ends.
		send = d.reportTerminalTask
	}
	err := send(context.Background(), report)
	if err != nil {
		t.Fatalf("report terminal task: %v", err)
	}
}

// Drop the first supervisor response after it has been produced. The worker
// retries the same report; the original durable record must remain unique.
func TestSingletonReportRetryAfterLostEnqueueAck(t *testing.T) {
	root := t.TempDir()
	arrivals := make(chan struct{}, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tokens/current/renew" {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		arrivals <- struct{}{}
		<-release
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	service := newSingletonReportTestService(t, root, server.URL)
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2, ServiceHandler: service.handle})
	if err != nil {
		t.Fatal(err)
	}
	workerSide, child, err := supervisor.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	supervisorSide, proxySide, err := supervisor.NewSocketPair()
	if err != nil {
		workerSide.Close()
		child.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- sup.ServeWorkerBudget(ctx, "generation-1", 1, supervisorSide) }()
	proxyDone := make(chan struct{}, 2)
	dropped := make(chan struct{}, 1)
	go func() {
		defer func() { proxyDone <- struct{}{} }()
		for {
			env, err := supervisor.ReadEnvelope(workerSide)
			if err != nil || supervisor.WriteEnvelope(proxySide, env) != nil {
				return
			}
		}
	}()
	go func() {
		defer func() { proxyDone <- struct{}{} }()
		lost := false
		for {
			env, err := supervisor.ReadEnvelope(proxySide)
			if err != nil {
				return
			}
			if !lost && env.Type == supervisor.MsgServiceResponse {
				lost = true
				dropped <- struct{}{}
				continue
			}
			if supervisor.WriteEnvelope(workerSide, env) != nil {
				return
			}
		}
	}()
	workerCtx, stopWorker := context.WithTimeout(context.Background(), 15*time.Second)
	defer stopWorker()
	cmd := exec.CommandContext(workerCtx, os.Args[0], "-test.run=^TestSingletonReportWorker$")
	cmd.Env = append(os.Environ(), "MULTICA_SINGLETON_TEST_WORKER=1", "MULTICA_SINGLETON_TEST_DROP_ACK=1",
		"MULTICA_SINGLETON_TEST_GEN=generation-1", "MULTICA_SINGLETON_TEST_ROOT="+root,
		"MULTICA_SINGLETON_TEST_SERVER="+server.URL, "MULTICA_SINGLETON_TEST_READY="+root+"/ready")
	cmd.ExtraFiles = []*os.File{child}
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stderr
	if err := cmd.Start(); err != nil {
		child.Close()
		cancel()
		_ = syscall.Shutdown(int(workerSide.Fd()), syscall.SHUT_RDWR)
		_ = syscall.Shutdown(int(proxySide.Fd()), syscall.SHUT_RDWR)
		_ = syscall.Shutdown(int(supervisorSide.Fd()), syscall.SHUT_RDWR)
		workerSide.Close()
		proxySide.Close()
		supervisorSide.Close()
		<-serveDone
		<-proxyDone
		<-proxyDone
		t.Fatal(err)
	}
	child.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		cancel()
		_ = syscall.Shutdown(int(workerSide.Fd()), syscall.SHUT_RDWR)
		_ = syscall.Shutdown(int(proxySide.Fd()), syscall.SHUT_RDWR)
		_ = syscall.Shutdown(int(supervisorSide.Fd()), syscall.SHUT_RDWR)
		workerSide.Close()
		proxySide.Close()
		supervisorSide.Close()
		<-serveDone
		<-proxyDone
		<-proxyDone
	}()
	select {
	case <-dropped:
	case <-time.After(5 * time.Second):
		t.Fatal("no supervisor enqueue acknowledgement was available to drop")
	}
	select {
	case <-arrivals:
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not replay the enqueued report")
	}
	select {
	case err := <-done:
		done <- err
		if err != nil {
			t.Fatalf("retry after lost acknowledgement failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("retry after lost acknowledgement did not complete")
	}
	store := newTerminalReportStore(Config{WorkspacesRoot: root, ServerBaseURL: server.URL, DaemonID: "singleton-test"})
	items, err := store.list()
	if err != nil || len(items) != 1 || items[0].report.output != "original result" {
		t.Fatalf("retry did not retain exactly the original durable report: items=%v err=%v", items, err)
	}
	select {
	case <-arrivals:
		t.Fatal("lost acknowledgement retry started a concurrent duplicate delivery")
	case <-time.After(250 * time.Millisecond):
	}
}

// Two workers must not concurrently send the same task's terminal callback.
func TestSingletonReportRetryAcrossWorkerProcesses(t *testing.T) {
	root := t.TempDir()
	arrivals := make(chan struct{}, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tokens/current/renew" {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		if r.URL.Path != "/api/daemon/tasks/task-1/complete" {
			http.Error(w, "unexpected endpoint", http.StatusNotFound)
			return
		}
		arrivals <- struct{}{}
		<-release
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	service := newSingletonReportTestService(t, root, server.URL)
	sup, err := supervisor.New(supervisor.Config{
		StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2, ServiceHandler: service.handle,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type worker struct {
		cmd        *exec.Cmd
		done       chan error
		sock       *os.File
		serverDone chan error
	}
	var workers []worker
	defer func() {
		close(release)
		for _, w := range workers {
			select {
			case <-w.done:
			case <-time.After(5 * time.Second):
				_ = w.cmd.Process.Kill()
				<-w.done
			}
			_ = w.sock.Close()
			<-w.serverDone
		}
	}()
	start := func(gen string) {
		parent, child, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		serverDone := make(chan error, 1)
		go func() { serverDone <- sup.ServeWorkerBudget(ctx, gen, 1, parent) }()
		cmd := exec.Command(os.Args[0], "-test.run=^TestSingletonReportWorker$")
		cmd.Env = append(os.Environ(), "MULTICA_SINGLETON_TEST_WORKER=1", "MULTICA_SINGLETON_TEST_GEN="+gen,
			"MULTICA_SINGLETON_TEST_ROOT="+root, "MULTICA_SINGLETON_TEST_SERVER="+server.URL,
			"MULTICA_SINGLETON_TEST_READY="+root+"/ready-"+gen)
		cmd.ExtraFiles = []*os.File{child}
		cmd.Stderr = os.Stderr
		cmd.Stdout = os.Stderr
		if err := cmd.Start(); err != nil {
			child.Close()
			parent.Close()
			t.Fatal(err)
		}
		_ = child.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		workers = append(workers, worker{cmd, done, parent, serverDone})
	}
	start("generation-1")
	select {
	case <-arrivals:
	case <-time.After(10 * time.Second):
		t.Fatal("first worker did not deliver its report")
	}
	// A worker may retire as soon as the supervisor has durably enqueued the
	// report, even while delivery to the server is still blocked.
	select {
	case err := <-workers[0].done:
		workers[0].done <- err
		if err != nil {
			t.Fatalf("first worker failed before durable enqueue: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not receive a durable enqueue acknowledgement while delivery was blocked")
	}
	store := newTerminalReportStore(Config{WorkspacesRoot: root, ServerBaseURL: server.URL, DaemonID: "singleton-test"})
	items, err := store.list()
	if err != nil || len(items) != 1 || items[0].report.taskID != "task-1" || items[0].report.output != "original result" {
		t.Fatalf("durable queue does not contain the original report: items=%v err=%v", items, err)
	}
	start("generation-2")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(root + "/ready-generation-2"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second worker did not reach report call")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-arrivals:
		t.Fatal("retry started a second delivery while the first was in flight")
	case err := <-workers[1].done:
		// Put the result back for the common cleanup path.
		workers[1].done <- err
		if err != nil {
			t.Fatalf("second worker failed before first delivery was released: %v", err)
		}
		items, err := store.list()
		if err != nil || len(items) != 1 || items[0].report.output != "original result" {
			t.Fatalf("duplicate enqueue changed the durable report: items=%v err=%v", items, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("duplicate enqueue was not acknowledged while delivery was blocked")
	}
}

func newSingletonReportTestService(t *testing.T, root, serverURL string) *supervisorReportService {
	t.Helper()
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	services := NewSupervisorDataServices(Config{WorkspacesRoot: root, ServerBaseURL: serverURL, DaemonID: "singleton-test"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	stop, err := services.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return services.reports
}

// A worker exits after enqueue; the supervisor must retain a rejected success
// and send the existing failure compensation exactly once after quarantine.
func TestSingletonReportRejectionCompensationAfterWorkerExit(t *testing.T) {
	root := t.TempDir()
	var complete, fail atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/tasks/task-1/complete":
			complete.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/api/daemon/tasks/task-1/fail":
			fail.Add(1)
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	d := New(Config{WorkspacesRoot: root, ServerBaseURL: server.URL, DaemonID: "singleton-test"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	base := time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC)
	now := base
	d.terminalReportNow = func() time.Time { return now }
	service := &supervisorReportService{daemon: d}
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2, ServiceHandler: service.handle})
	if err != nil {
		t.Fatal(err)
	}
	parent, child, err := supervisor.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.ServeWorkerBudget(ctx, "generation-1", 1, parent) }()
	workerCtx, stopWorker := context.WithTimeout(context.Background(), 15*time.Second)
	defer stopWorker()
	cmd := exec.CommandContext(workerCtx, os.Args[0], "-test.run=^TestSingletonReportWorker$")
	cmd.Env = append(os.Environ(), "MULTICA_SINGLETON_TEST_WORKER=1", "MULTICA_SINGLETON_TEST_GEN=generation-1", "MULTICA_SINGLETON_TEST_ROOT="+root, "MULTICA_SINGLETON_TEST_SERVER="+server.URL, "MULTICA_SINGLETON_TEST_READY="+root+"/ready")
	cmd.ExtraFiles = []*os.File{child}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	err = cmd.Start()
	child.Close()
	if err == nil {
		err = cmd.Wait()
	}
	cancel()
	_ = syscall.Shutdown(int(parent.Fd()), syscall.SHUT_RDWR)
	parent.Close()
	<-done
	if err != nil {
		t.Fatalf("worker: %v", err)
	}
	for _, elapsed := range []time.Duration{0, 5 * time.Minute, terminalReportPermanentRejectionAge} {
		now = base.Add(elapsed)
		d.replayPendingTerminalReports(context.Background())
	}
	if complete.Load() != terminalReportPermanentRejectionLimit || fail.Load() != 1 {
		t.Fatalf("completion attempts = %d, compensation attempts = %d", complete.Load(), fail.Load())
	}
	body, err := os.ReadFile(filepath.Join(d.terminalReports.failedDir(), terminalReportFileName("task-1")))
	if err != nil || !strings.Contains(string(body), "original result") {
		t.Fatalf("original result not retained in failed queue: %s, %v", body, err)
	}
	d.replayPendingTerminalReports(context.Background())
	if fail.Load() != 1 {
		t.Fatalf("compensation repeated: %d", fail.Load())
	}
}

// An ACK may be lost after the server has already accepted and removed the
// queued report. Retrying the same request must not create a new delivery.
func TestSupervisorReportRetryAfterDelivery(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	d := New(Config{WorkspacesRoot: t.TempDir(), ServerBaseURL: server.URL, DaemonID: "singleton-test"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service := &supervisorReportService{daemon: d}
	record, err := persistedTerminalReport(terminalTaskReport{kind: terminalTaskReportComplete, taskID: "task-1", output: "original"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	req := supervisor.ServiceRequestPayload{Op: supervisor.ServiceOpEnqueueReport, Data: data}
	if resp := service.handle("generation-1", req); !resp.OK {
		t.Fatalf("enqueue: %s", resp.Error)
	}
	d.replayPendingTerminalReports(context.Background())
	if resp := service.handle("generation-1", req); !resp.OK {
		t.Fatalf("retry: %s", resp.Error)
	}
	d.replayPendingTerminalReports(context.Background())
	if calls.Load() != 1 {
		t.Fatalf("deliveries = %d, want 1", calls.Load())
	}
}
