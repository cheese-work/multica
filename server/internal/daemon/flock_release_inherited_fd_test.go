//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"testing"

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

func TestGoSlotExpireAndCloseRunFreeSlotWhileForkedChildStillHoldsFD(t *testing.T) {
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
