package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
	if code := runDaemonWorker([]string{"--profile"}); code != 2 {
		t.Fatalf("runDaemonWorker with a profile flag and no value exit = %d, want 2", code)
	}
}

func TestParseDaemonWorkerArgs(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		profile string
		ok      bool
	}{
		{nil, "", true},
		{[]string{"--profile", "dev"}, "dev", true},
		{[]string{"--profile=dev"}, "dev", true},
		{[]string{"--profile"}, "", false},
		{[]string{"dev"}, "", false},
		{[]string{"--profile", "a", "b"}, "", false},
	} {
		profile, ok := parseDaemonWorkerArgs(tc.args)
		if profile != tc.profile || ok != tc.ok {
			t.Errorf("parseDaemonWorkerArgs(%q) = %q, %v; want %q, %v", tc.args, profile, ok, tc.profile, tc.ok)
		}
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

	// Direct launch of the real compiled binary in worker mode must fail closed
	// and leave no state behind: no profile, no daemon id, no config.
	untouched := t.TempDir()
	directCmd := exec.Command(binPath, supervisor.WorkerHelperArg, "--profile", "direct")
	directCmd.Env = append(os.Environ(), "HOME="+untouched, "USERPROFILE="+untouched)
	out, err := directCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("direct launch of %s %s unexpectedly succeeded: %s", binPath, supervisor.WorkerHelperArg, out)
	}
	if !strings.Contains(string(out), supervisor.ErrMissingParentChannel.Error()) {
		t.Fatalf("direct worker launch output = %q, want %q", string(out), supervisor.ErrMissingParentChannel)
	}

	if entries, err := os.ReadDir(untouched); err != nil || len(entries) != 0 {
		t.Fatalf("direct worker launch touched its home: %v (err %v)", entries, err)
	}

	// The worker is a real daemon: it needs a profile with credentials and a
	// control plane, and an agent CLI to register.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	profileDir := filepath.Join(home, ".multica", "profiles", "cli-smoke")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "config.json"), []byte(`{"token":"pat_cli_smoke"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	agentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "claude"), []byte("#!/bin/sh\necho '2.1.100 (Claude Code)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", agentDir+":/usr/bin:/bin")
	var (
		hitsMu sync.Mutex
		claims int
	)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/daemon/workspaces":
			_, _ = w.Write([]byte(`[{"id":"ws-1","name":"ws"}]`))
		case "/api/daemon/register":
			_, _ = w.Write([]byte(`{"runtimes":[{"id":"rt-1","name":"claude","provider":"claude","status":"online"}]}`))
		case "/api/daemon/tasks/claim":
			hitsMu.Lock()
			claims++
			hitsMu.Unlock()
			_, _ = w.Write([]byte(`{"tasks":[]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer control.Close()
	t.Setenv("MULTICA_SERVER_URL", control.URL)
	t.Setenv("MULTICA_WORKSPACES_ROOT", filepath.Join(home, "workspaces"))

	// Real supervisor -> real compiled multica binary worker smoke.
	binID, err := supervisor.VerifyBinaryFile(binPath, "")
	if err != nil {
		t.Fatalf("VerifyBinaryFile: %v", err)
	}
	stateDir := t.TempDir()
	workerLog := filepath.Join(stateDir, "workers.log")
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := os.ReadFile(workerLog)
			t.Logf("worker output:\n%s", out)
		}
	})
	sup, err := supervisor.New(supervisor.Config{
		Profile:            "cli-smoke",
		StateDir:           stateDir,
		LogPath:            workerLog,
		WorkerBinary:       binPath,
		ExpectedHash:       binID.Digest,
		WorkerArgs:         []string{supervisor.WorkerHelperArg, "--profile", "cli-smoke"},
		HealthPort:         0,
		MaxConcurrentTasks: 2,
		CLIVersion:         version,
		CLICommit:          buildCommit,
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

	// The worker is a daemon, not a stub: once active it claims through the
	// supervisor budget.
	claimDeadline := time.Now().Add(10 * time.Second)
	for {
		hitsMu.Lock()
		n := claims
		hitsMu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(claimDeadline) {
			t.Fatal("active worker never claimed tasks")
		}
		time.Sleep(25 * time.Millisecond)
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
