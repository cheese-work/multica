//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestExecSlotHelperProcess is a real OS subprocess helper that acquires a
// profile-scoped flock execution slot and holds it until signalled or SIGKILLed.
func TestExecSlotHelperProcess(t *testing.T) {
	if os.Getenv("MULTICA_TEST_EXEC_SLOT_HELPER") != "1" {
		return
	}
	os.Exit(runExecSlotHelper())
}

func runExecSlotHelper() int {
	dir := os.Getenv("MULTICA_TEST_EXEC_SLOT_DIR")
	maxCap, err := strconv.Atoi(os.Getenv("MULTICA_TEST_EXEC_SLOT_CAP"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bad cap: %v\n", err)
		return 2
	}
	readyFile := os.Getenv("MULTICA_TEST_EXEC_SLOT_READY")
	releaseFile := os.Getenv("MULTICA_TEST_EXEC_SLOT_RELEASE")

	pool, err := newFlockTaskSlotPool(dir, maxCap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "newFlockTaskSlotPool: %v\n", err)
		return 3
	}
	lease, err := pool.TryAcquire(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "TryAcquire: %v\n", err)
		return 4
	}
	if lease == nil {
		fmt.Fprintln(os.Stderr, "busy")
		return 5
	}
	defer lease.release()

	if readyFile != "" {
		_ = os.WriteFile(readyFile, []byte(strconv.Itoa(lease.index)), 0o600)
	}
	if releaseFile == "" {
		return 0
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(releaseFile); err == nil {
			return 0
		}
		time.Sleep(15 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "timed out waiting for release signal")
	return 6
}

func makeValidExecSlotDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "execution-slots")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func startExecSlotHelper(t *testing.T, dir string, capN int, readyFile, releaseFile string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestExecSlotHelperProcess$")
	cmd.Env = append(os.Environ(),
		"MULTICA_TEST_EXEC_SLOT_HELPER=1",
		"MULTICA_TEST_EXEC_SLOT_DIR="+dir,
		"MULTICA_TEST_EXEC_SLOT_CAP="+strconv.Itoa(capN),
		"MULTICA_TEST_EXEC_SLOT_READY="+readyFile,
		"MULTICA_TEST_EXEC_SLOT_RELEASE="+releaseFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd
}

// Two real OS worker processes contend at max=2; third launch fails until release;
// SIGKILL of a worker releases its kernel flock immediately.
func TestFlockExecutionSlotsTwoWorkersContentionAndCrashRelease(t *testing.T) {
	dir := makeValidExecSlotDir(t)
	ctrlDir := t.TempDir()

	ready1 := filepath.Join(ctrlDir, "ready1")
	rel1 := filepath.Join(ctrlDir, "rel1")
	ready2 := filepath.Join(ctrlDir, "ready2")
	rel2 := filepath.Join(ctrlDir, "rel2")

	cmd1 := startExecSlotHelper(t, dir, 2, ready1, rel1)
	waitForTestFile(t, ready1, 5*time.Second)

	cmd2 := startExecSlotHelper(t, dir, 2, ready2, rel2)
	waitForTestFile(t, ready2, 5*time.Second)

	// 3rd launch at max=2 must fail while both workers hold slots.
	pool3, err := newFlockTaskSlotPool(dir, 2)
	if err != nil {
		t.Fatalf("newFlockTaskSlotPool: %v", err)
	}
	if lease3, err := pool3.TryAcquire(context.Background()); err != nil || lease3 != nil {
		if lease3 != nil {
			lease3.release()
		}
		t.Fatalf("3rd launch at max=2 unexpectedly succeeded: lease=%v err=%v", lease3, err)
	}

	// Clean release of worker 1 allows 3rd launch.
	if err := os.WriteFile(rel1, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd1.Wait(); err != nil {
		t.Fatalf("worker 1 exit: %v", err)
	}
	lease3, err := pool3.TryAcquire(context.Background())
	if err != nil || lease3 == nil {
		t.Fatalf("3rd launch after worker 1 release failed: lease=%v err=%v", lease3, err)
	}

	// Still at max=2 (lease3 + worker 2): 4th launch must fail.
	if lease4, err := pool3.TryAcquire(context.Background()); err != nil || lease4 != nil {
		if lease4 != nil {
			lease4.release()
		}
		t.Fatalf("4th launch at max=2 unexpectedly succeeded")
	}

	// SIGKILL worker 2 (crash without cleanup): kernel closes flock FD immediately.
	if err := cmd2.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL worker 2: %v", err)
	}
	_ = cmd2.Wait()

	lease4, err := pool3.TryAcquire(context.Background())
	if err != nil || lease4 == nil {
		t.Fatalf("launch after SIGKILL crash release failed: lease=%v err=%v", lease4, err)
	}
	lease4.release()
	lease3.release()
}

// Invalid and symlink lock directories or lock files fail closed without unlinking.
func TestFlockExecutionSlotsRejectsInvalidAndSymlinkLockFiles(t *testing.T) {
	t.Parallel()

	t.Run("relative dir", func(t *testing.T) {
		if _, err := newFlockTaskSlotPool("relative/slots", 2); !errors.Is(err, errExecSlotUnavailable) {
			t.Fatalf("relative dir = %v, want errExecSlotUnavailable", err)
		}
	})

	t.Run("symlink dir", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if _, err := newFlockTaskSlotPool(linkDir, 2); !errors.Is(err, errExecSlotUnavailable) {
			t.Fatalf("symlink dir = %v, want errExecSlotUnavailable", err)
		}
	})

	t.Run("bad dir mode", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "bad-mode-dir")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := newFlockTaskSlotPool(dir, 2); !errors.Is(err, errExecSlotUnavailable) {
			t.Fatalf("0755 dir = %v, want errExecSlotUnavailable", err)
		}
	})

	t.Run("symlink slot file", func(t *testing.T) {
		dir := makeValidExecSlotDir(t)
		pool, err := newFlockTaskSlotPool(dir, 2)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "outside")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		slot0 := filepath.Join(dir, "slot-0")
		if err := os.Symlink(target, slot0); err != nil {
			t.Fatal(err)
		}
		if lease, err := pool.TryAcquire(context.Background()); !errors.Is(err, errExecSlotUnavailable) || lease != nil {
			t.Fatalf("symlink slot-0: lease=%v err=%v, want errExecSlotUnavailable", lease, err)
		}
		if _, err := os.Lstat(slot0); err != nil {
			t.Fatalf("symlink slot-0 was unexpectedly removed: %v", err)
		}
	})

	t.Run("symlink acquire.lock", func(t *testing.T) {
		dir := makeValidExecSlotDir(t)
		pool, err := newFlockTaskSlotPool(dir, 2)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "outside")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "acquire.lock")); err != nil {
			t.Fatal(err)
		}
		if lease, err := pool.TryAcquire(context.Background()); !errors.Is(err, errExecSlotUnavailable) || lease != nil {
			t.Fatalf("symlink acquire.lock: lease=%v err=%v, want errExecSlotUnavailable", lease, err)
		}
	})

	t.Run("bad slot file mode", func(t *testing.T) {
		dir := makeValidExecSlotDir(t)
		pool, err := newFlockTaskSlotPool(dir, 2)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "slot-1"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(dir, "slot-1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if lease, err := pool.TryAcquire(context.Background()); !errors.Is(err, errExecSlotUnavailable) || lease != nil {
			t.Fatalf("0644 slot-1: lease=%v err=%v, want errExecSlotUnavailable", lease, err)
		}
	})

	t.Run("non-regular slot file", func(t *testing.T) {
		dir := makeValidExecSlotDir(t)
		pool, err := newFlockTaskSlotPool(dir, 2)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "slot-0"), 0o600); err != nil {
			t.Fatal(err)
		}
		if lease, err := pool.TryAcquire(context.Background()); !errors.Is(err, errExecSlotUnavailable) || lease != nil {
			t.Fatalf("directory slot-0: lease=%v err=%v, want errExecSlotUnavailable", lease, err)
		}
	})
}

// Cap shrink forbids new slots above the new limit (even when slot-0 is free
// and only higher-numbered slot-2 is held) and never kills running holders.
func TestFlockExecutionSlotsCapShrinkDrainsNaturally(t *testing.T) {
	t.Parallel()
	dir := makeValidExecSlotDir(t)

	pool, err := newFlockTaskSlotPool(dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	l0, err := pool.TryAcquire(context.Background())
	if err != nil || l0 == nil {
		t.Fatalf("acquire slot 0: %v", err)
	}
	l1, err := pool.TryAcquire(context.Background())
	if err != nil || l1 == nil {
		t.Fatalf("acquire slot 1: %v", err)
	}
	l2, err := pool.TryAcquire(context.Background())
	if err != nil || l2 == nil {
		t.Fatalf("acquire slot 2: %v", err)
	}
	// Release l0 so slot-0 is free while slot-1 and slot-2 remain held (2 active).
	l0.release()

	// Shrink cap from 3 to 2: total held = 2, so even though slot-0 is free,
	// a new acquire must be refused until total held drops below 2.
	pool.SetCap(2)
	if extra, err := pool.TryAcquire(context.Background()); err != nil || extra != nil {
		if extra != nil {
			extra.release()
		}
		t.Fatalf("acquired slot after cap shrink to 2 with 2 held (slot-1, slot-2): lease=%v err=%v", extra, err)
	}

	// Shrink further to 1 while 2 are still held: release l1 -> 1 held (slot-2) == 1, still busy!
	pool.SetCap(1)
	l1.release()
	if extra, err := pool.TryAcquire(context.Background()); err != nil || extra != nil {
		if extra != nil {
			extra.release()
		}
		t.Fatalf("acquired slot after cap shrink to 1 with slot-2 held: lease=%v err=%v", extra, err)
	}

	// Release l2 -> 0 held < 1: now 1 slot can be acquired.
	l2.release()
	lNew, err := pool.TryAcquire(context.Background())
	if err != nil || lNew == nil {
		t.Fatalf("acquire after drain under shrunk cap failed: lease=%v err=%v", lNew, err)
	}
	lNew.release()
}

// Go-build slot pool (GoSlotDir) and execution slot pool (ExecutionSlotDir)
// stay strictly isolated even under full saturation of either pool.
func TestFlockExecutionSlotsAndGoSlotPoolStaySeparate(t *testing.T) {
	t.Parallel()
	execDir := makeValidExecSlotDir(t)
	goDir := makeValidGoSlotDir(t)

	execPool, err := newFlockTaskSlotPool(execDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	goMgr := newGoSlotManager(goDir)
	defer goMgr.Close()
	goRun := goMgr.openRun("task-go-sep")

	// Saturate all 3 Go-build slots; execution slots must remain acquirable.
	var goLeases []string
	for i := 0; i < goSlotCount; i++ {
		lid, _, _, err := goMgr.Acquire(goRun)
		if err != nil {
			t.Fatalf("go Acquire %d: %v", i, err)
		}
		goLeases = append(goLeases, lid)
	}
	if _, _, _, err := goMgr.Acquire(goRun); !errors.Is(err, errGoSlotBusy) {
		t.Fatalf("4th go Acquire = %v, want errGoSlotBusy", err)
	}

	el0, err := execPool.TryAcquire(context.Background())
	if err != nil || el0 == nil {
		t.Fatalf("execution slot blocked by saturated Go slots: lease=%v err=%v", el0, err)
	}
	el1, err := execPool.TryAcquire(context.Background())
	if err != nil || el1 == nil {
		t.Fatalf("second execution slot blocked by saturated Go slots: lease=%v err=%v", el1, err)
	}
	for _, lid := range goLeases {
		_ = goMgr.Release(goRun, lid)
	}

	// Now execution pool is saturated at 2/2; Go-build slots must remain acquirable.
	if el2, err := execPool.TryAcquire(context.Background()); err != nil || el2 != nil {
		if el2 != nil {
			el2.release()
		}
		t.Fatalf("3rd execution slot unexpectedly acquired")
	}
	lid, _, _, err := goMgr.Acquire(goRun)
	if err != nil {
		t.Fatalf("go slot blocked by saturated execution slots: %v", err)
	}
	_ = goMgr.Release(goRun, lid)
	el0.release()
	el1.release()

	// Configuring ExecutionSlotDir == GoSlotDir must fail closed.
	d := New(Config{
		ServerBaseURL:      "http://127.0.0.1:1",
		WorkerMode:         true,
		MaxConcurrentTasks: 2,
		GoSlotDir:          goDir,
		ExecutionSlotDir:   goDir,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := d.ensureTaskSlotPool(); err == nil {
		t.Fatal("expected error when ExecutionSlotDir equals GoSlotDir")
	}
}

// Park/resume and cancellation on real flock leases: a parked local_directory
// task releases its kernel flock so another task/worker can use the slot, and
// reacquires without exceeding cap; cancellation frees/avoids leaking any flock.
func TestFlockExecutionSlotsParkResumeAndCancellation(t *testing.T) {
	t.Parallel()
	execDir := makeValidExecSlotDir(t)
	localDir := t.TempDir()
	realLocalDir, err := filepath.EvalSymlinks(localDir)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := json.Marshal(localDirectoryRef{LocalPath: localDir, DaemonID: "daemon"})
	if err != nil {
		t.Fatal(err)
	}

	waiting := make(chan struct{})
	waitingCap := make(chan struct{})
	var waitingOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/wait-local-directory") {
			waitingOnce.Do(func() { close(waiting) })
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "dispatched"})
	}))
	t.Cleanup(srv.Close)

	d := New(Config{
		ServerBaseURL:      srv.URL,
		DaemonID:           "daemon",
		WorkerMode:         true,
		ExecutionSlotDir:   execDir,
		MaxConcurrentTasks: 1,
	}, slog.New(slog.NewTextHandler(&executionCapacityWaitWriter{signal: waitingCap}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	d.cancelPollInterval = time.Hour
	if err := d.ensureTaskSlotPool(); err != nil {
		t.Fatal(err)
	}

	releaseHolder, err := d.localPathLocks.Acquire(context.Background(), realLocalDir, "holder", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseHolder)

	lease, err := d.slotPool.TryAcquire(context.Background())
	if err != nil || lease == nil {
		t.Fatalf("acquire initial flock slot: lease=%v err=%v", lease, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		release, abort := d.acquireLocalDirectoryLockIfNeeded(ctx, Task{
			ID:        "waiter",
			RuntimeID: "rt",
			ProjectResources: []ProjectResourceData{{
				ID: "res", ResourceType: localDirectoryResourceType, ResourceRef: ref,
			}},
		}, d.logger, lease)
		if release != nil {
			release()
		}
		lease.release()
		done <- abort
	}()

	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("waiter never parked on directory")
	}

	// While waiter is parked, a second independent pool/worker can take the single flock slot!
	pool2, err := newFlockTaskSlotPool(execDir, 1)
	if err != nil {
		t.Fatal(err)
	}
	var otherLease *taskSlotLease
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		otherLease, err = pool2.TryAcquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if otherLease != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if otherLease == nil {
		t.Fatal("parked task did not release its flock slot")
	}

	// Free the directory while otherLease still occupies the single flock slot;
	// waiter must block in slot reacquisition without exceeding max=1.
	releaseHolder()
	select {
	case <-waitingCap:
	case <-time.After(3 * time.Second):
		t.Fatal("waiter did not reach slot reacquisition")
	}
	select {
	case abort := <-done:
		t.Fatalf("waiter resumed while flock slot was occupied (abort=%v)", abort)
	case <-time.After(100 * time.Millisecond):
	}

	// Now release otherLease; waiter must reacquire flock and complete.
	otherLease.release()
	select {
	case abort := <-done:
		if abort {
			t.Fatal("waiter aborted unexpectedly on resume")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waiter did not resume after flock slot freed")
	}

	// Verify cancelled Acquire leaks no flock.
	busyLease, err := pool2.TryAcquire(context.Background())
	if err != nil || busyLease == nil {
		t.Fatalf("reacquire after resume failed: lease=%v err=%v", busyLease, err)
	}
	cctx, ccancel := context.WithCancel(context.Background())
	clease := newTaskSlotLeaseFromPool(d.slotPool, 0, nil, nil)
	clease.release() // ensure unheld
	cerrCh := make(chan error, 1)
	go func() { cerrCh <- clease.acquire(cctx) }()
	time.Sleep(40 * time.Millisecond)
	ccancel()
	if err := <-cerrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled flock acquire = %v, want context.Canceled", err)
	}
	busyLease.release()
	checkFree, err := pool2.TryAcquire(context.Background())
	if err != nil || checkFree == nil {
		t.Fatalf("flock leaked after cancelled acquire: lease=%v err=%v", checkFree, err)
	}
	checkFree.release()
}

// Legacy single-process mode (!WorkerMode && ExecutionSlotDir == "") preserves
// the in-memory channel semaphore without creating profile execution-slots.
func TestFlockExecutionSlotsLegacySingleProcessPreserved(t *testing.T) {
	tmpHome := t.TempDir()
	redirectTestHome(t, tmpHome)

	profile := "legacy-single"
	profileDir := filepath.Join(tmpHome, ".multica", "profiles", profile)
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}

	d := New(Config{
		ServerBaseURL:      "http://127.0.0.1:1",
		Profile:            profile,
		WorkerMode:         false,
		MaxConcurrentTasks: 2,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := d.ensureTaskSlotPool(); err != nil {
		t.Fatalf("ensureTaskSlotPool legacy: %v", err)
	}
	if d.slotPool.isFlock() {
		t.Fatal("legacy single-process mode unexpectedly enabled flock slot pool")
	}
	if _, err := os.Stat(filepath.Join(profileDir, "execution-slots")); !os.IsNotExist(err) {
		t.Fatalf("legacy single-process mode created execution-slots dir: %v", err)
	}

	l1, err := d.slotPool.TryAcquire(context.Background())
	if err != nil || l1 == nil {
		t.Fatalf("legacy TryAcquire 1: lease=%v err=%v", l1, err)
	}
	l2, err := d.slotPool.TryAcquire(context.Background())
	if err != nil || l2 == nil {
		t.Fatalf("legacy TryAcquire 2: lease=%v err=%v", l2, err)
	}
	if l3, err := d.slotPool.TryAcquire(context.Background()); err != nil || l3 != nil {
		t.Fatalf("legacy TryAcquire 3 at max=2: lease=%v err=%v", l3, err)
	}
	l1.release()
	l2.release()
}
