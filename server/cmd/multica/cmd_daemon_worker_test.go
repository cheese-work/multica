package main

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

func TestRunDaemonWorkerRejectsDirectLaunch(t *testing.T) {
	t.Setenv(supervisor.WorkerChannelEnv, "")
	t.Setenv(supervisor.WorkerGenIDEnv, "")
	t.Setenv(supervisor.WorkerSupervisorPIDEnv, "")

	if code := runDaemonWorker(nil); code != 1 {
		t.Fatalf("runDaemonWorker direct launch exit = %d, want 1", code)
	}
	if code := runDaemonWorker([]string{"unexpected"}); code != 2 {
		t.Fatalf("runDaemonWorker with args exit = %d, want 2", code)
	}
}

func TestBuiltMulticaBinarySupervisorSmokeAndDirectWorkerRefusal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux supervisor binary smoke test requires Linux")
	}

	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "multica-test-bin")
	// TestMain moves the working directory, so resolve the package dir from this file.
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve caller path")
	}
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Dir = filepath.Dir(self)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/multica failed: %v\n%s", err, out)
	}

	// Direct launch of the real compiled binary in worker mode must fail closed.
	directCmd := exec.Command(binPath, supervisor.WorkerHelperArg)
	out, err := directCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("direct launch of %s %s unexpectedly succeeded: %s", binPath, supervisor.WorkerHelperArg, out)
	}
	if !strings.Contains(string(out), supervisor.ErrMissingParentChannel.Error()) {
		t.Fatalf("direct worker launch output = %q, want %q", string(out), supervisor.ErrMissingParentChannel)
	}

	// Real supervisor -> real compiled multica binary worker smoke.
	binID, err := supervisor.VerifyBinaryFile(binPath, "")
	if err != nil {
		t.Fatalf("VerifyBinaryFile: %v", err)
	}
	stateDir := t.TempDir()
	sup, err := supervisor.New(supervisor.Config{
		Profile:      "cli-smoke",
		StateDir:     stateDir,
		WorkerBinary: binPath,
		ExpectedHash: binID.Digest,
		WorkerArgs:   []string{supervisor.WorkerHelperArg},
		HealthPort:   0,
		CLIVersion:   version,
		CLICommit:    buildCommit,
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

	deadline := time.Now().Add(10 * time.Second)
	var snap supervisor.Snapshot
	for time.Now().Before(deadline) {
		snap = sup.Snapshot()
		if snap.State == supervisor.StateActive && snap.ActiveWorker != nil {
			break
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("supervisor exited prematurely: %v", runErr)
		case <-time.After(25 * time.Millisecond):
		}
	}
	if snap.State != supervisor.StateActive || snap.ActiveWorker == nil {
		t.Fatalf("supervisor did not reach active state: %+v", snap)
	}
	if snap.ActiveWorker.BinaryDigest != binID.Digest {
		t.Fatalf("worker binary digest = %q, want %q", snap.ActiveWorker.BinaryDigest, binID.Digest)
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
}
