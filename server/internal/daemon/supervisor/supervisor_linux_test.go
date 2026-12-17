//go:build linux

package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	testSupervisorHelperModeEnv = "MULTICA_TEST_SUPERVISOR_HELPER_MODE"
	testSupervisorMarkerEnv     = "MULTICA_TEST_SUPERVISOR_MARKER"
	testSupervisorProfileEnv    = "MULTICA_TEST_SUPERVISOR_PROFILE"
	testSupervisorHomeEnv       = "MULTICA_TEST_SUPERVISOR_HOME"
)

type recordedProcess struct {
	Role string
	ID   ProcessIdentity
}

type osProcessHarness struct {
	t         *testing.T
	mu        sync.Mutex
	processes []recordedProcess
}

func newOSProcessHarness(t *testing.T) *osProcessHarness {
	t.Helper()
	h := &osProcessHarness{t: t}
	t.Cleanup(func() {
		h.cleanupAll()
	})
	return h
}

func (h *osProcessHarness) record(role string, id ProcessIdentity) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.processes = append(h.processes, recordedProcess{Role: role, ID: id})
}

func (h *osProcessHarness) cleanupAll() {
	h.mu.Lock()
	procs := append([]recordedProcess(nil), h.processes...)
	h.mu.Unlock()

	for i := len(procs) - 1; i >= 0; i-- {
		p := procs[i]
		if p.ID.PID <= 1 {
			continue
		}
		cur, err := ReadProcessIdentity(p.ID.PID)
		if err != nil || !p.ID.Matches(cur) {
			continue
		}
		_ = syscall.Kill(p.ID.PID, syscall.SIGKILL)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			cur, err := ReadProcessIdentity(p.ID.PID)
			if err != nil || !p.ID.Matches(cur) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func runSupervisorHelperWorker(markerPath string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := RunWorker(ctx, os.Getenv, WorkerCallbacks{
		OnPrepared: func() (PreparedInfo, error) {
			return PreparedInfo{
				CLIVersion: "test-v1",
				CLICommit:  strings.Repeat("b", 40),
				Ready:      true,
			}, nil
		},
		OnShutdown: func(ctx context.Context) error {
			if markerPath != "" {
				_ = os.WriteFile(markerPath, []byte("clean-shutdown"), 0o600)
			}
			return nil
		},
		OnParentDeath: func() {
			if markerPath != "" {
				_ = os.WriteFile(markerPath, []byte("parent-death"), 0o600)
			}
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestSupervisorHelperMain(t *testing.T) {
	mode := os.Getenv(testSupervisorHelperModeEnv)
	if mode == "" {
		return
	}
	home := os.Getenv(testSupervisorHomeEnv)
	if home != "" {
		t.Setenv("HOME", home)
		t.Setenv("MULTICA_TASK_CONFIG_ROOT", home)
	}
	markerPath := os.Getenv(testSupervisorMarkerEnv)

	switch mode {
	case "worker":
		os.Exit(runSupervisorHelperWorker(markerPath))
	case "worker-quiesce":
		os.Exit(runSupervisorQuiesceHelperWorker(markerPath))
	case "worker-budget":
		os.Exit(runSupervisorBudgetHelperWorker(markerPath))
	case "worker-quiesce-budget":
		os.Exit(runSupervisorQuiesceBudgetHelperWorker(markerPath))

	case "parent-die":
		// Spawn a child worker and exit without sending Shutdown so the worker
		// observes parent death / IPC loss.
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		parentSock, childSock, err := NewSocketPair()
		if err != nil {
			os.Exit(2)
		}
		cmd := exec.Command(exe, "-test.run=^TestSupervisorHelperMain$")
		cmd.Env = append(os.Environ(),
			testSupervisorHelperModeEnv+"=worker",
			testSupervisorMarkerEnv+"="+markerPath,
			WorkerChannelEnv+"=3",
			WorkerGenIDEnv+"=gen-parent-die",
			WorkerSupervisorPIDEnv+"="+strconv.Itoa(os.Getpid()),
		)
		cmd.ExtraFiles = []*os.File{childSock}
		if err := cmd.Start(); err != nil {
			os.Exit(2)
		}
		_ = childSock.Close()
		genID := "gen-parent-die"
		var env Envelope
		if err := ReadEnvelopeInto(parentSock, &env); err != nil {
			os.Exit(2)
		}
		if err := env.Validate(genID, 0, 0); err != nil || env.Type != MsgPrepared {
			os.Exit(2)
		}
		// Persist child PID so outer test can track and verify exact exit.
		if pidFile := os.Getenv("MULTICA_TEST_CHILD_PID_FILE"); pidFile != "" {
			id, _ := ReadProcessIdentity(cmd.Process.Pid)
			data, _ := json.Marshal(id)
			_ = os.WriteFile(pidFile, data, 0o600)
		}
		if err := WriteEnvelope(parentSock, Envelope{
			ProtocolVersion: ProtocolVersion,
			Type:            MsgActivate,
			GenerationID:    genID,
			Epoch:           1,
			Seq:             1,
		}); err != nil {
			os.Exit(2)
		}
		if err := ReadEnvelopeInto(parentSock, &env); err != nil || env.Type != MsgActiveAck {
			os.Exit(2)
		}
		// Exit immediately without closing cleanly / sending MsgShutdown.
		os.Exit(0)
	}
}

func TestWorkerRejectsDirectLaunchWithoutInheritedChannel(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("no env var", func(t *testing.T) {
		cmd := exec.Command(exe, "-test.run=^TestSupervisorHelperMain$")
		cmd.Env = append(os.Environ(), testSupervisorHelperModeEnv+"=worker")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected direct worker launch to fail, output: %s", out)
		}
		if !strings.Contains(string(out), ErrMissingParentChannel.Error()) {
			t.Fatalf("expected %q in output, got: %s", ErrMissingParentChannel, out)
		}
	})

	t.Run("non-socket fd (regular file)", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "not-a-socket")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		cmd := exec.Command(exe, "-test.run=^TestSupervisorHelperMain$")
		cmd.Env = append(os.Environ(),
			testSupervisorHelperModeEnv+"=worker",
			WorkerChannelEnv+"=3",
			WorkerGenIDEnv+"=gen-fake",
			WorkerSupervisorPIDEnv+"="+strconv.Itoa(os.Getppid()),
		)
		cmd.ExtraFiles = []*os.File{f}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected worker with regular-file FD to fail, output: %s", out)
		}
		if !strings.Contains(string(out), ErrMissingParentChannel.Error()) {
			t.Fatalf("expected %q in output, got: %s", ErrMissingParentChannel, out)
		}
	})
}

func TestWorkerExitsOnParentDeath(t *testing.T) {
	harness := newOSProcessHarness(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "worker-marker")
	childPIDFile := filepath.Join(dir, "child-id.json")

	cmd := exec.Command(exe, "-test.run=^TestSupervisorHelperMain$")
	cmd.Env = append(os.Environ(),
		testSupervisorHelperModeEnv+"=parent-die",
		testSupervisorMarkerEnv+"="+markerPath,
		"MULTICA_TEST_CHILD_PID_FILE="+childPIDFile,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("parent-die launcher failed: %v\n%s", err, out)
	}

	rawID, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatalf("read child identity: %v", err)
	}
	var childID ProcessIdentity
	if err := json.Unmarshal(rawID, &childID); err != nil {
		t.Fatal(err)
	}
	harness.record("worker", childID)

	// Child worker must observe parent death / IPC loss and exit cleanly.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(markerPath)
		if err == nil && string(data) == "parent-death" {
			// Also confirm process actually terminated.
			cur, rerr := ReadProcessIdentity(childID.PID)
			if rerr != nil || !childID.Matches(cur) {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("worker PID %d did not exit on parent death (marker=%q)", childID.PID, func() string {
		b, _ := os.ReadFile(markerPath)
		return string(b)
	}())
}

func TestWorkerRejectsWrongProtocolAndReplayedEpochOverSocketpair(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("wrong protocol in Activate", func(t *testing.T) {
		harness := newOSProcessHarness(t)
		parentSock, childSock, err := NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		defer parentSock.Close()
		cmd := exec.Command(exe, "-test.run=^TestSupervisorHelperMain$")
		cmd.Env = append(os.Environ(),
			testSupervisorHelperModeEnv+"=worker",
			WorkerChannelEnv+"=3",
			WorkerGenIDEnv+"=gen-bad-proto",
			WorkerSupervisorPIDEnv+"="+strconv.Itoa(os.Getpid()),
		)
		cmd.ExtraFiles = []*os.File{childSock}
		var outBuf strings.Builder
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_ = childSock.Close()
		if id, rerr := ReadProcessIdentity(cmd.Process.Pid); rerr == nil {
			harness.record("worker", id)
		}

		var env Envelope
		if err := ReadEnvelopeInto(parentSock, &env); err != nil {
			t.Fatal(err)
		}
		if err := WriteEnvelope(parentSock, Envelope{
			ProtocolVersion: ProtocolVersion + 7,
			Type:            MsgActivate,
			GenerationID:    "gen-bad-proto",
			Epoch:           1,
			Seq:             1,
		}); err != nil {
			t.Fatal(err)
		}
		err = cmd.Wait()
		if err == nil {
			t.Fatalf("expected worker to fail on wrong protocol, output: %s", outBuf.String())
		}
		if !strings.Contains(outBuf.String(), ErrProtocolMismatch.Error()) {
			t.Fatalf("expected %q in stderr, got: %s", ErrProtocolMismatch, outBuf.String())
		}
	})

	t.Run("replayed zero epoch in Activate", func(t *testing.T) {
		harness := newOSProcessHarness(t)
		parentSock, childSock, err := NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		defer parentSock.Close()
		cmd := exec.Command(exe, "-test.run=^TestSupervisorHelperMain$")
		cmd.Env = append(os.Environ(),
			testSupervisorHelperModeEnv+"=worker",
			WorkerChannelEnv+"=3",
			WorkerGenIDEnv+"=gen-bad-epoch",
			WorkerSupervisorPIDEnv+"="+strconv.Itoa(os.Getpid()),
		)
		cmd.ExtraFiles = []*os.File{childSock}
		var outBuf strings.Builder
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_ = childSock.Close()
		if id, rerr := ReadProcessIdentity(cmd.Process.Pid); rerr == nil {
			harness.record("worker", id)
		}

		var env Envelope
		if err := ReadEnvelopeInto(parentSock, &env); err != nil {
			t.Fatal(err)
		}
		if err := WriteEnvelope(parentSock, Envelope{
			ProtocolVersion: ProtocolVersion,
			Type:            MsgActivate,
			GenerationID:    "gen-bad-epoch",
			Epoch:           0,
			Seq:             1,
		}); err != nil {
			t.Fatal(err)
		}
		err = cmd.Wait()
		if err == nil {
			t.Fatalf("expected worker to fail on epoch 0, output: %s", outBuf.String())
		}
		if !strings.Contains(outBuf.String(), ErrReplayedEpoch.Error()) {
			t.Fatalf("expected %q in stderr, got: %s", ErrReplayedEpoch, outBuf.String())
		}
	})
}

func TestSupervisorServiceStartupFailureReleasesLock(t *testing.T) {
	stateDir := t.TempDir()
	want := errors.New("service startup failed")
	sup, err := New(Config{
		StateDir: stateDir, WorkerBinary: "/bin/true",
		StartServices: func(context.Context) (func(), error) { return nil, want },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Run(context.Background()); !errors.Is(err, want) {
		t.Fatalf("Run error = %v, want %v", err, want)
	}
	lock, err := acquireExclusiveLock(filepath.Join(stateDir, "daemon.lock"))
	if err != nil {
		t.Fatalf("profile lock retained after failure: %v", err)
	}
	lock.Close()
}

func TestSupervisorRealParentWorkerSmokeAndSingleOwner(t *testing.T) {
	harness := newOSProcessHarness(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	profile := "supervisor-smoke"
	stateDir := filepath.Join(home, ".multica", "profiles", profile)
	markerPath := filepath.Join(home, "clean-marker")
	var starts, stops atomic.Int32

	binID, err := VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatalf("VerifyBinaryFile self: %v", err)
	}

	sup, err := New(Config{
		Profile:      profile,
		StateDir:     stateDir,
		WorkerBinary: exe,
		ExpectedHash: binID.Digest,
		WorkerArgs:   []string{"-test.run=^TestSupervisorHelperMain$"},
		WorkerEnv: []string{
			testSupervisorHelperModeEnv + "=worker",
			testSupervisorMarkerEnv + "=" + markerPath,
			testSupervisorHomeEnv + "=" + home,
		},
		HealthPort: 0,
		CLIVersion: "test-sup-v1",
		CLICommit:  strings.Repeat("c", 40),
		StartServices: func(ctx context.Context) (func(), error) {
			starts.Add(1)
			lock, err := acquireExclusiveLock(filepath.Join(stateDir, "daemon.lock"))
			if err == nil {
				lock.Close()
				return nil, errors.New("services started before profile lock")
			}
			return func() {
				if _, err := os.Stat(markerPath); err != nil {
					t.Errorf("services stopped before worker shutdown: %v", err)
				}
				lock, err := acquireExclusiveLock(filepath.Join(stateDir, "daemon.lock"))
				if err == nil {
					lock.Close()
					t.Error("profile lock released before services stopped")
				}
				stops.Add(1)
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("supervisor.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- sup.Run(ctx)
	}()

	// Wait for supervisor to report active worker and live health listener.
	var status Snapshot
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status = sup.Snapshot()
		if status.State == StateActive && status.HealthPort > 0 && status.ActiveWorker != nil {
			break
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("supervisor exited prematurely: %v", runErr)
		case <-time.After(25 * time.Millisecond):
		}
	}
	if status.State != StateActive || status.ActiveWorker == nil || status.HealthPort <= 0 {
		t.Fatalf("supervisor did not reach active state: %+v", status)
	}
	if starts.Load() != 1 || stops.Load() != 0 {
		t.Fatalf("services while active: starts=%d stops=%d", starts.Load(), stops.Load())
	}
	harness.record("worker", status.ActiveWorker.Process)

	// 1. Verify single lock owner: competing flock on daemon.lock must fail EWOULDBLOCK.
	lockPath := filepath.Join(stateDir, "daemon.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open daemon.lock: %v", err)
	}
	flockErr := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	_ = lockFile.Close()
	if !errors.Is(flockErr, unix.EWOULDBLOCK) {
		t.Fatalf("expected daemon.lock to be held exclusively by supervisor, got %v", flockErr)
	}

	// 2. Verify single PID file owner == supervisor PID (not worker PID).
	pidBytes, err := os.ReadFile(filepath.Join(stateDir, "daemon.pid"))
	if err != nil {
		t.Fatalf("read daemon.pid: %v", err)
	}
	if strings.TrimSpace(string(pidBytes)) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("daemon.pid = %q, want supervisor PID %d (worker PID %d)", string(pidBytes), os.Getpid(), status.ActiveWorker.Process.PID)
	}

	// 3. Verify daemon.port and fixed /health listener report supervisor PID and active generation.
	portBytes, err := os.ReadFile(filepath.Join(stateDir, "daemon.port"))
	if err != nil {
		t.Fatalf("read daemon.port: %v", err)
	}
	var portRec struct {
		Port int `json:"port"`
		PID  int `json:"pid"`
	}
	if err := json.Unmarshal(portBytes, &portRec); err != nil {
		t.Fatal(err)
	}
	if portRec.PID != os.Getpid() || portRec.Port != status.HealthPort {
		t.Fatalf("daemon.port = %+v, want pid=%d port=%d", portRec, os.Getpid(), status.HealthPort)
	}

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", status.HealthPort))
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health status = %d: %s", resp.StatusCode, body)
	}
	var health map[string]any
	if err := json.Unmarshal(body, &health); err != nil {
		t.Fatal(err)
	}
	if health["pid"] != float64(os.Getpid()) {
		t.Fatalf("health pid = %v, want supervisor PID %d", health["pid"], os.Getpid())
	}
	if health["status"] != "running" {
		t.Fatalf("health status = %v, want running", health["status"])
	}
	if health["profile"] != profile {
		t.Fatalf("health profile = %v, want %q", health["profile"], profile)
	}

	// 4. Verify generation receipt persisted atomically with process identity and binary digest.
	receipts, err := ListGenerationReceipts(filepath.Join(stateDir, "generations"))
	if err != nil {
		t.Fatalf("ListGenerationReceipts: %v", err)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts count = %d, want 1", len(receipts))
	}
	rec := receipts[0]
	if rec.GenerationID != status.ActiveWorker.GenerationID || rec.Epoch != 1 || rec.BinaryDigest != binID.Digest {
		t.Fatalf("unexpected generation receipt: %+v", rec)
	}
	if rec.Supervisor.PID != os.Getpid() || rec.Worker.PID != status.ActiveWorker.Process.PID {
		t.Fatalf("receipt PIDs mismatch: %+v", rec)
	}

	// 5. Graceful shutdown cleans child, port, pid, and lock.
	cancel()
	select {
	case runErr := <-errCh:
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("supervisor shutdown error: %v", runErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not shut down cleanly")
	}
	if starts.Load() != 1 || stops.Load() != 1 {
		t.Fatalf("services after shutdown: starts=%d stops=%d", starts.Load(), stops.Load())
	}

	marker, err := os.ReadFile(markerPath)
	if err != nil || string(marker) != "clean-shutdown" {
		t.Fatalf("worker clean shutdown marker = %q (%v), want clean-shutdown", string(marker), err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "daemon.port")); !os.IsNotExist(err) {
		t.Fatalf("daemon.port should be removed on shutdown, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "daemon.pid")); !os.IsNotExist(err) {
		t.Fatalf("daemon.pid should be removed on shutdown, stat err = %v", err)
	}

	// Lock must now be free.
	lockFile2, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile2.Close()
	if err := unix.Flock(int(lockFile2.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("daemon.lock still held after supervisor exit: %v", err)
	}

	// Worker process must be dead.
	if cur, err := ReadProcessIdentity(status.ActiveWorker.Process.PID); err == nil && status.ActiveWorker.Process.Matches(cur) {
		t.Fatalf("worker PID %d still alive after supervisor shutdown", status.ActiveWorker.Process.PID)
	}

	// Confirm legacy net.Listen check works (no residual port listener).
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", status.HealthPort))
	if err != nil {
		t.Fatalf("health port still bound after shutdown: %v", err)
	}
	_ = ln.Close()
}

func runSupervisorQuiesceHelperWorker(markerDir string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Bind a generation-private task listener and run a live pipe subprocess
	// whose lifetime is tied to ctx (must survive Quiesce/Resume and close only on Shutdown).
	taskLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	taskSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("task-ok"))
	})}
	go func() { _ = taskSrv.Serve(taskLn) }()

	// Spawn a real live pipe child inside the worker.
	pipeCmd := exec.CommandContext(ctx, "sh", "-c", "while true; do echo pipe-tick; sleep 0.05; done")
	stdout, err := pipeCmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := pipeCmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var pipeLines atomic.Int64
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			n := pipeLines.Add(1)
			if markerDir != "" {
				_ = os.WriteFile(filepath.Join(markerDir, "pipe-count"), []byte(strconv.FormatInt(n, 10)), 0o600)
			}
		}
	}()

	err = RunWorker(ctx, os.Getenv, WorkerCallbacks{
		OnPrepared: func() (PreparedInfo, error) {
			return PreparedInfo{
				CLIVersion:     "test-v1",
				CLICommit:      strings.Repeat("b", 40),
				TaskListenAddr: taskLn.Addr().String(),
				Ready:          true,
			}, nil
		},
		OnQuiesce: func(qctx context.Context) (QuiescedPayload, error) {
			if markerDir != "" {
				_ = os.WriteFile(filepath.Join(markerDir, "quiesced"), []byte(taskLn.Addr().String()), 0o600)
			}
			return QuiescedPayload{
				TaskListenAddr: taskLn.Addr().String(),
				ActiveTasks:    1,
				HeldTaskIDs:    []string{"task-pipe-1"},
				Settled:        true,
			}, nil
		},
		OnResume: func(rctx context.Context, epoch uint64) error {
			if markerDir != "" {
				_ = os.WriteFile(filepath.Join(markerDir, "resumed"), []byte(strconv.FormatUint(epoch, 10)), 0o600)
			}
			return nil
		},
		OnShutdown: func(sctx context.Context) error {
			cancel()
			_ = taskSrv.Close()
			_ = pipeCmd.Wait()
			if markerDir != "" {
				_ = os.WriteFile(filepath.Join(markerDir, "clean-shutdown"), []byte("ok"), 0o600)
			}
			return nil
		},
	})
	_ = taskSrv.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestSupervisorQuiesceResumeAndMonotonicShutdownSeq(t *testing.T) {
	harness := newOSProcessHarness(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	profile := "supervisor-quiesce"
	stateDir := filepath.Join(home, ".multica", "profiles", profile)
	markerDir := t.TempDir()

	binID, err := VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatalf("VerifyBinaryFile self: %v", err)
	}

	sup, err := New(Config{
		Profile:      profile,
		StateDir:     stateDir,
		WorkerBinary: exe,
		ExpectedHash: binID.Digest,
		WorkerArgs:   []string{"-test.run=^TestSupervisorHelperMain$"},
		WorkerEnv: []string{
			testSupervisorHelperModeEnv + "=worker-quiesce",
			testSupervisorMarkerEnv + "=" + markerDir,
			testSupervisorHomeEnv + "=" + home,
		},
		HealthPort: 0,
		CLIVersion: "test-sup-v1",
		CLICommit:  strings.Repeat("c", 40),
	})
	if err != nil {
		t.Fatalf("supervisor.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- sup.Run(ctx)
	}()

	var status Snapshot
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status = sup.Snapshot()
		if status.State == StateActive && status.ActiveWorker != nil {
			break
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("supervisor exited prematurely: %v", runErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if status.State != StateActive || status.ActiveWorker == nil {
		t.Fatalf("supervisor did not reach active state: %+v", status)
	}
	harness.record("worker", status.ActiveWorker.Process)

	// Quiesce over real socketpair.
	qPayload, err := sup.Quiesce(ctx, "slice2-test")
	if err != nil {
		t.Fatalf("sup.Quiesce: %v", err)
	}
	if !qPayload.Settled || qPayload.Epoch != 1 || qPayload.TaskListenAddr == "" {
		t.Fatalf("unexpected QuiescedPayload: %+v", qPayload)
	}
	if sup.Snapshot().State != StateQuiesced {
		t.Fatalf("state after Quiesce = %q, want %q", sup.Snapshot().State, StateQuiesced)
	}

	// Verify live pipe keeps producing ticks and task listener keeps serving while quiesced.
	beforePipe, _ := os.ReadFile(filepath.Join(markerDir, "pipe-count"))
	beforeN, _ := strconv.ParseInt(strings.TrimSpace(string(beforePipe)), 10, 64)
	pipeMoved := false
	for d := time.Now().Add(2 * time.Second); time.Now().Before(d); {
		afterPipe, _ := os.ReadFile(filepath.Join(markerDir, "pipe-count"))
		afterN, _ := strconv.ParseInt(strings.TrimSpace(string(afterPipe)), 10, 64)
		if afterN > beforeN {
			pipeMoved = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !pipeMoved {
		t.Fatalf("live pipe stalled during Quiesce (count stayed at %d)", beforeN)
	}
	resp, err := http.Get("http://" + qPayload.TaskListenAddr + "/")
	if err != nil {
		t.Fatalf("task listener unreachable during Quiesce: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("task listener status = %d, want 200", resp.StatusCode)
	}

	// Resume without granting a new epoch.
	if err := sup.Resume(ctx); err != nil {
		t.Fatalf("sup.Resume: %v", err)
	}
	if sup.Snapshot().State != StateActive || sup.Snapshot().Epoch != 1 {
		t.Fatalf("unexpected state after Resume: %+v", sup.Snapshot())
	}

	// Shutdown must cleanly close task listener and send monotonic outSeq (verified in unit test below).
	cancel()
	select {
	case runErr := <-errCh:
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("supervisor shutdown error: %v", runErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not shut down cleanly")
	}
	if _, err := os.Stat(filepath.Join(markerDir, "clean-shutdown")); err != nil {
		t.Fatalf("missing clean-shutdown marker: %v", err)
	}
}

func TestShutdownWorkerUsesMonotonicOutSeq(t *testing.T) {
	parentSock, childSock, err := NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	defer parentSock.Close()
	defer childSock.Close()

	sup, err := New(Config{
		Profile:      "seq-test",
		StateDir:     t.TempDir(),
		WorkerBinary: "/bin/true",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sup.epochs.ValidateGrant(1)

	gotCh := make(chan Envelope, 1)
	go func() {
		env, rerr := ReadEnvelope(childSock)
		if rerr == nil {
			gotCh <- env
			ack, _ := NewEnvelope(MsgCleanupAck, "gen-seq", 1, 2, CleanupAckPayload{CleanupConfirmed: true})
			_ = WriteEnvelope(childSock, ack)
		}
	}()

	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	sess := &workerSession{
		sock:    parentSock,
		process: cmd.Process,
		waitCh:  waitCh,
		genID:   "gen-seq",
		outSeq:  3, // Activate(1), Quiesce(2), Resume(3) -> next must be 4
	}
	if err := sup.shutdownWorker(sess); err != nil {
		t.Fatalf("shutdownWorker: %v", err)
	}
	env := <-gotCh
	if env.Type != MsgShutdown || env.Seq != 4 {
		t.Fatalf("shutdown envelope = {type=%s seq=%d}, want {type=%s seq=4}", env.Type, env.Seq, MsgShutdown)
	}
}

func runSupervisorBudgetHelperWorker(markerDir string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var clientReady atomic.Pointer[ServiceClient]
	err := RunWorker(ctx, os.Getenv, WorkerCallbacks{
		OnPrepared: func() (PreparedInfo, error) {
			return PreparedInfo{
				CLIVersion: "test-v1",
				CLICommit:  strings.Repeat("b", 40),
				Ready:      true,
			}, nil
		},
		OnServiceClient: func(client *ServiceClient) {
			clientReady.Store(client)
			go func() {
				res, ok, rerr := client.Reserve(ctx, 2)
				if rerr == nil && ok {
					_, _ = client.CommitClaim(ctx, res.ID, []BudgetTaskSpec{
						{TaskID: "ipc-issue-1", IsNonDM: true},
					})
				}
				if markerDir != "" {
					snap := fmt.Sprintf("ok=%v err=%v granted=%d", ok, rerr, res.GrantedSlots)
					_ = os.WriteFile(filepath.Join(markerDir, "budget-reserved"), []byte(snap), 0o600)
				}
			}()
		},
		OnShutdown: func(sctx context.Context) error {
			if c := clientReady.Load(); c != nil {
				c.ReleaseTask(sctx, "ipc-issue-1")
			}
			cancel()
			return nil
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestSupervisorRunWorkerServiceClientBudgetAndCrashRelease(t *testing.T) {
	harness := newOSProcessHarness(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	profile := "supervisor-budget"
	stateDir := filepath.Join(home, ".multica", "profiles", profile)
	markerDir := t.TempDir()

	binID, err := VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatalf("VerifyBinaryFile self: %v", err)
	}

	sup, err := New(Config{
		Profile:      profile,
		StateDir:     stateDir,
		WorkerBinary: exe,
		ExpectedHash: binID.Digest,
		WorkerArgs:   []string{"-test.run=^TestSupervisorHelperMain$"},
		WorkerEnv: []string{
			testSupervisorHelperModeEnv + "=worker-budget",
			testSupervisorMarkerEnv + "=" + markerDir,
			testSupervisorHomeEnv + "=" + home,
		},
		HealthPort:         0,
		CLIVersion:         "test-sup-v1",
		CLICommit:          strings.Repeat("c", 40),
		MaxConcurrentTasks: 2,
		ReservedChatSlots:  1,
	})
	if err != nil {
		t.Fatalf("supervisor.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- sup.Run(ctx)
	}()

	var status Snapshot
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status = sup.Snapshot()
		if status.State == StateActive && status.ActiveWorker != nil {
			break
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("supervisor exited prematurely: %v", runErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	harness.record("worker", status.ActiveWorker.Process)

	// Wait for worker to reserve & commit ipc-issue-1 via MsgServiceRequest over socketpair.
	markerPath := filepath.Join(markerDir, "budget-reserved")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(markerPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("worker never completed MsgServiceRequest budget commit: %v", err)
	}
	snap := sup.Budget().Snapshot()
	if snap.ActiveNonParked != 1 || snap.ActiveNonDM != 1 {
		t.Fatalf("unexpected supervisor budget snapshot: %+v", snap)
	}

	// Non-DM cap is 2-1=1, so another non-DM reservation must see MaxNonDMTasks == 0.
	rOther, ok := sup.Budget().Reserve("gen-other", 1)
	if !ok || rOther.MaxNonDMTasks == nil || *rOther.MaxNonDMTasks != 0 {
		t.Fatalf("other generation reserve = %+v, ok=%v; want MaxNonDMTasks=0", rOther, ok)
	}
	sup.Budget().Abandon("gen-other", rOther.ID)

	// SIGKILL the worker process (unexpected crash): supervisor must observe exit
	// and automatically release generation's budget entries.
	if err := syscall.Kill(status.ActiveWorker.Process.PID, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL worker: %v", err)
	}
	select {
	case <-errCh:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not exit after worker SIGKILL")
	}

	afterCrash := sup.Budget().Snapshot()
	if afterCrash.ActiveTotal != 0 || afterCrash.ActiveNonDM != 0 || afterCrash.ReservedSlots != 0 {
		t.Fatalf("budget leaked after worker SIGKILL: %+v", afterCrash)
	}
}

func runSupervisorQuiesceBudgetHelperWorker(markerDir string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var clientReady atomic.Pointer[ServiceClient]
	err := RunWorker(ctx, os.Getenv, WorkerCallbacks{
		OnPrepared: func() (PreparedInfo, error) {
			return PreparedInfo{
				CLIVersion: "test-v1",
				CLICommit:  strings.Repeat("b", 40),
				Ready:      true,
			}, nil
		},
		OnServiceClient: func(client *ServiceClient) {
			clientReady.Store(client)
		},
		OnQuiesce: func(qctx context.Context) (QuiescedPayload, error) {
			c := clientReady.Load()
			if c == nil {
				return QuiescedPayload{}, errors.New("service client not initialized")
			}
			rpcCtx, rpcCancel := context.WithTimeout(qctx, 1500*time.Millisecond)
			defer rpcCancel()
			start := time.Now()
			res, ok, rerr := c.Reserve(rpcCtx, 1)
			var commitErr error
			if rerr == nil && ok {
				_, commitErr = c.CommitClaim(rpcCtx, res.ID, []BudgetTaskSpec{
					{TaskID: "quiesce-rpc-1", IsNonDM: true},
				})
			}
			elapsed := time.Since(start)
			if markerDir != "" {
				snap := fmt.Sprintf("reserve_ok=%v reserve_err=%v commit_err=%v elapsed=%s", ok, rerr, commitErr, elapsed)
				_ = os.WriteFile(filepath.Join(markerDir, "quiesce-rpc-result"), []byte(snap), 0o600)
			}
			if rerr != nil {
				return QuiescedPayload{}, fmt.Errorf("reserve during quiesce: %w", rerr)
			}
			if !ok {
				return QuiescedPayload{}, errors.New("reserve during quiesce denied")
			}
			if commitErr != nil {
				return QuiescedPayload{}, fmt.Errorf("commit during quiesce: %w", commitErr)
			}
			return QuiescedPayload{
				ActiveTasks: 1,
				HeldTaskIDs: []string{"quiesce-rpc-1"},
				Settled:     true,
			}, nil
		},
		OnShutdown: func(sctx context.Context) error {
			if c := clientReady.Load(); c != nil {
				_ = c.ReleaseTask(sctx, "quiesce-rpc-1")
			}
			cancel()
			return nil
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestSupervisorQuiesceWithInFlightBudgetRPC(t *testing.T) {
	harness := newOSProcessHarness(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	profile := "supervisor-quiesce-budget"
	stateDir := filepath.Join(home, ".multica", "profiles", profile)
	markerDir := t.TempDir()

	binID, err := VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatalf("VerifyBinaryFile self: %v", err)
	}

	const prepareTimeout = 4 * time.Second
	sup, err := New(Config{
		Profile:      profile,
		StateDir:     stateDir,
		WorkerBinary: exe,
		ExpectedHash: binID.Digest,
		WorkerArgs:   []string{"-test.run=^TestSupervisorHelperMain$"},
		WorkerEnv: []string{
			testSupervisorHelperModeEnv + "=worker-quiesce-budget",
			testSupervisorMarkerEnv + "=" + markerDir,
			testSupervisorHomeEnv + "=" + home,
		},
		HealthPort:         0,
		CLIVersion:         "test-sup-v1",
		CLICommit:          strings.Repeat("c", 40),
		PrepareTimeout:     prepareTimeout,
		MaxConcurrentTasks: 2,
		ReservedChatSlots:  1,
	})
	if err != nil {
		t.Fatalf("supervisor.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- sup.Run(ctx)
	}()

	var status Snapshot
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status = sup.Snapshot()
		if status.State == StateActive && status.ActiveWorker != nil {
			break
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("supervisor exited prematurely: %v", runErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if status.State != StateActive || status.ActiveWorker == nil {
		t.Fatalf("supervisor did not reach active state: %+v", status)
	}
	harness.record("worker", status.ActiveWorker.Process)

	qCtx, qCancel := context.WithTimeout(ctx, prepareTimeout)
	defer qCancel()
	start := time.Now()
	qPayload, err := sup.Quiesce(qCtx, "budget-rpc-during-quiesce")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("sup.Quiesce failed after %s (marker=%q): %v", elapsed, func() string {
			b, _ := os.ReadFile(filepath.Join(markerDir, "quiesce-rpc-result"))
			return string(b)
		}(), err)
	}
	if !qPayload.Settled {
		t.Fatalf("expected settled quiesce payload, got %+v", qPayload)
	}
	if elapsed >= prepareTimeout/2 {
		t.Fatalf("sup.Quiesce took %s (>= PrepareTimeout/2 %s), expected fast non-blocking reply", elapsed, prepareTimeout/2)
	}

	markerBytes, err := os.ReadFile(filepath.Join(markerDir, "quiesce-rpc-result"))
	if err != nil {
		t.Fatalf("read quiesce-rpc-result: %v", err)
	}
	marker := string(markerBytes)
	if !strings.Contains(marker, "reserve_ok=true reserve_err=<nil> commit_err=<nil>") {
		t.Fatalf("unexpected quiesce budget RPC result: %q", marker)
	}

	snap := sup.Budget().Snapshot()
	if snap.ActiveNonParked != 1 || snap.ActiveNonDM != 1 {
		t.Fatalf("unexpected budget snapshot after quiesce RPC: %+v", snap)
	}

	cancel()
	select {
	case runErr := <-errCh:
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("supervisor shutdown error: %v", runErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not shut down cleanly")
	}
	if after := sup.Budget().Snapshot(); after.ActiveTotal != 0 || after.ActiveNonDM != 0 {
		t.Fatalf("budget leaked after clean shutdown: %+v", after)
	}
}

func TestShutdownWorkerRequiresPositiveCleanupAck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ack     *CleanupAckPayload
		wantErr bool
	}{
		{"confirmed", &CleanupAckPayload{CleanupConfirmed: true}, false},
		{"unconfirmed", &CleanupAckPayload{Error: "task tree still running"}, true},
		{"missing", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, child, err := NewSocketPair()
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			defer child.Close()
			s, err := New(Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true"})
			if err != nil {
				t.Fatal(err)
			}
			wait := make(chan error, 1)
			sess := &workerSession{genID: "cleanup", sock: parent, waitCh: wait}
			if err := s.startSessionReader(sess); err != nil {
				t.Fatal(err)
			}
			go func() {
				defer func() { _ = child.Close(); wait <- nil }()
				if _, err := ReadEnvelope(child); err != nil {
					return
				}
				if tc.ack != nil {
					ack, _ := NewEnvelope(MsgCleanupAck, sess.genID, 1, 1, *tc.ack)
					_ = WriteEnvelope(child, ack)
				}
			}()
			if err := s.shutdownWorker(sess); (err != nil) != tc.wantErr {
				t.Fatalf("shutdownWorker error = %v, want error %t", err, tc.wantErr)
			}
		})
	}
}

func TestWorkerSignalWithoutSupervisorShutdown(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	s, err := New(Config{
		StateDir: home, WorkerBinary: exe,
		WorkerArgs: []string{"-test.run=^TestSupervisorHelperMain$"},
		WorkerEnv:  []string{testSupervisorHelperModeEnv + "=worker", testSupervisorHomeEnv + "=" + home},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := CurrentProcessIdentity()
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.startWorker(t.Context(), Target{WorkerBinary: exe}, id, RoleActive)
	if err != nil {
		t.Fatal(err)
	}
	defer s.reapUnused(p)
	if err := s.activateWorker(t.Context(), p, 1, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.exited:
		if p.exitErr == nil {
			t.Fatal("worker reported clean shutdown without a supervisor request")
		}
	case <-time.After(s.cfg.ShutdownTimeout + 2*time.Second):
		t.Fatal("worker ignored SIGTERM while the supervisor was unresponsive")
	}
}
