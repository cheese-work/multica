//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A fork()ed child shares the parent's open file descriptions until execve()
// closes its O_CLOEXEC copies. Closing only the parent's fd therefore does not
// drop the flock while such a child is in that window. Releasing a slot must
// unlock the open file description explicitly (LOCK_UN) so the slot is free
// immediately. dup() models the child's inherited copy deterministically.

func dupHold(t *testing.T, f *os.File) int {
	t.Helper()
	fd, err := unix.Dup(int(f.Fd()))
	if err != nil {
		t.Fatalf("dup: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

func TestGoSlotReleaseFreesSlotWhileForkedChildStillHoldsFD(t *testing.T) {
	t.Parallel()
	mgr := newGoSlotManager(makeValidGoSlotDir(t))
	defer mgr.Close()
	run := mgr.openRun("task-inherit")

	var ids []string
	for i := 0; i < goSlotCount; i++ {
		id, _, _, err := mgr.Acquire(run)
		if err != nil {
			t.Fatalf("Acquire %d: %v", i, err)
		}
		mgr.mu.Lock()
		dupHold(t, mgr.leases[id].file)
		mgr.mu.Unlock()
		ids = append(ids, id)
	}
	for _, id := range ids {
		if err := mgr.Release(run, id); err != nil {
			t.Fatalf("Release: %v", err)
		}
	}
	id, _, _, err := mgr.Acquire(run)
	if err != nil {
		t.Fatalf("Acquire after Release with inherited fd = %v, want success (not errGoSlotBusy=%v)", err, errors.Is(err, errGoSlotBusy))
	}
	_ = mgr.Release(run, id)
}

func TestGoSlotCloseRunFreesSlotWhileForkedChildStillHoldsFD(t *testing.T) {
	t.Parallel()
	mgr := newGoSlotManager(makeValidGoSlotDir(t))
	defer mgr.Close()
	run := mgr.openRun("task-inherit-close")
	for i := 0; i < goSlotCount; i++ {
		id, _, _, err := mgr.Acquire(run)
		if err != nil {
			t.Fatalf("Acquire %d: %v", i, err)
		}
		mgr.mu.Lock()
		dupHold(t, mgr.leases[id].file)
		mgr.mu.Unlock()
	}
	mgr.closeRun(run)
	run2 := mgr.openRun("task-inherit-after")
	id, _, _, err := mgr.Acquire(run2)
	if err != nil {
		t.Fatalf("Acquire after closeRun with inherited fd = %v", err)
	}
	_ = mgr.Release(run2, id)
}

func TestExecSlotLeaseReleaseFreesSlotWhileForkedChildStillHoldsFD(t *testing.T) {
	t.Parallel()
	pool, err := newFlockTaskSlotPool(makeValidExecSlotDir(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	l, err := pool.TryAcquire(context.Background())
	if err != nil || l == nil {
		t.Fatalf("acquire: lease=%v err=%v", l, err)
	}
	l.mu.Lock()
	dupHold(t, l.file)
	l.mu.Unlock()
	l.release()

	l2, err := pool.TryAcquire(context.Background())
	if err != nil || l2 == nil {
		t.Fatalf("acquire after release with inherited fd: lease=%v err=%v", l2, err)
	}
	l2.release()
}

// acquireHeldWithDup acquires one go slot and dups its lock fd (the forked
// child's inherited copy).
func acquireHeldWithDup(t *testing.T, mgr *goSlotManager, run *goSlotRun) string {
	t.Helper()
	id, _, _, err := mgr.Acquire(run)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	mgr.mu.Lock()
	dupHold(t, mgr.leases[id].file)
	mgr.mu.Unlock()
	return id
}

func saturateWithDups(t *testing.T, mgr *goSlotManager, run *goSlotRun) []string {
	t.Helper()
	var ids []string
	for i := 0; i < goSlotCount; i++ {
		ids = append(ids, acquireHeldWithDup(t, mgr, run))
	}
	return ids
}

func requireGoSlotsFree(t *testing.T, mgr *goSlotManager, why string) {
	t.Helper()
	probe := mgr.openRun("probe-" + why)
	for i := 0; i < goSlotCount; i++ {
		if _, _, _, err := mgr.Acquire(probe); err != nil {
			t.Fatalf("%s: Acquire %d = %v, want success", why, i, err)
		}
	}
}

func TestGoSlotTimerExpiryFreesSlotWhileForkedChildStillHoldsFD(t *testing.T) {
	t.Parallel()
	mgr := newGoSlotManager(makeValidGoSlotDir(t))
	mgr.ttl = 30 * time.Millisecond
	defer mgr.Close()
	run := mgr.openRun("task-expire")
	saturateWithDups(t, mgr, run)

	deadline := time.Now().Add(5 * time.Second)
	for {
		probe := mgr.openRun("probe-expire")
		_, _, _, err := mgr.Acquire(probe)
		if err == nil {
			return
		}
		mgr.closeRun(probe)
		if !errors.Is(err, errGoSlotBusy) || time.Now().After(deadline) {
			t.Fatalf("slot not freed after timer expiry with inherited fd: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGoSlotHeartbeatExpiryFreesSlotWhileForkedChildStillHoldsFD(t *testing.T) {
	t.Parallel()
	mgr := newGoSlotManager(makeValidGoSlotDir(t))
	defer mgr.Close()
	base := time.Now()
	var mu sync.Mutex
	offset := time.Duration(0)
	mgr.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return base.Add(offset) }
	run := mgr.openRun("task-hb-expire")
	ids := saturateWithDups(t, mgr, run)

	mu.Lock()
	offset = mgr.ttl + time.Minute
	mu.Unlock()
	for _, id := range ids {
		if _, err := mgr.Heartbeat(run, id); !errors.Is(err, errGoSlotExpired) {
			t.Fatalf("Heartbeat = %v, want errGoSlotExpired", err)
		}
	}
	requireGoSlotsFree(t, mgr, "heartbeat-expiry")
}

func TestGoSlotManagerCloseFreesSlotsWhileForkedChildStillHoldsFD(t *testing.T) {
	t.Parallel()
	dir := makeValidGoSlotDir(t)
	mgr := newGoSlotManager(dir)
	saturateWithDups(t, mgr, mgr.openRun("task-mgr-close"))
	mgr.Close()
	mgr2 := newGoSlotManager(dir)
	defer mgr2.Close()
	requireGoSlotsFree(t, mgr2, "manager-close")
}

func TestCloseFlockHelpersUnlockWhileDescriptionIsShared(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/lock"
	open := func() *os.File {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	other := open()
	defer other.Close()
	tryLock := func() bool {
		err := unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			_ = unix.Flock(int(other.Fd()), unix.LOCK_UN)
		}
		return err == nil
	}

	f := open()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	dupHold(t, f)
	closeFlockFile(f)
	if !tryLock() {
		t.Fatal("closeFlockFile left the lock held by a shared description")
	}

	// closeFlockFD also covers the shared (LOCK_SH) probe lock.
	fd, err := unix.Open(path, unix.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	dup, err := unix.Dup(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dup)
	closeFlockFD(fd)
	if !tryLock() {
		t.Fatal("closeFlockFD left the lock held by a shared description")
	}
}

// Real fork/exec traffic while the exec-slot acquire path takes and drops its
// transient coordination, probe and non-chosen locks must never make a fully
// released pool look busy.
func TestExecSlotAcquireReleaseUnderConcurrentSpawns(t *testing.T) {
	t.Parallel()
	const capN = 3
	pool, err := newFlockTaskSlotPool(makeValidExecSlotDir(t), capN)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var spawned atomic.Int64
	var firstErr atomic.Value
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if err := exec.Command("true").Run(); err != nil {
						firstErr.CompareAndSwap(nil, err)
					} else {
						spawned.Add(1)
					}
				}
			}
		}()
	}
	defer func() {
		close(stop)
		wg.Wait()
		// The test only means something if fork/exec really ran.
		if spawned.Load() == 0 {
			t.Errorf("no subprocess spawned successfully; first error: %v", firstErr.Load())
		}
	}()

	for round := 0; round < 100; round++ {
		var held []*taskSlotLease
		for i := 0; i < capN; i++ {
			l, err := pool.TryAcquire(context.Background())
			if err != nil || l == nil {
				t.Fatalf("round %d acquire %d: lease=%v err=%v", round, i, l, err)
			}
			held = append(held, l)
		}
		for _, l := range held {
			l.release()
		}
	}
}
