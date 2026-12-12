//go:build !windows

package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

// holdTaskLock takes the env root's .task_lock on its own open file
// description, the way a running execution in ANOTHER daemon process holds it
// (flock conflicts across open file descriptions, so this models a holder the
// in-memory active-task guard of this Daemon does not know about).
func holdTaskLock(t *testing.T, envRoot string) (release func()) {
	t.Helper()
	if err := os.MkdirAll(envRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(envRoot, ".task_lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		t.Fatalf("flock: %v", err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}
}

// CHE-12509 D2: with upstream's 50 GiB quota trim and 24h checkout GC on by
// default, a GC in one daemon process must never evict an env root that a task
// in another process (a supervised worker generation still draining) runs in.
func TestReserveEnvRootForGC_RefusesRootHeldByAnotherProcess(t *testing.T) {
	t.Parallel()
	d := &Daemon{}
	envRoot := filepath.Join(t.TempDir(), "ws", "task-held")

	release := holdTaskLock(t, envRoot)
	if held, err := execenv.EnvRootHeldByLiveExecution(envRoot); err != nil || !held {
		t.Fatalf("probe = (%v, %v), want held", held, err)
	}
	if rel, ok := d.reserveEnvRootForGC(envRoot); ok {
		rel()
		t.Fatal("GC reserved an env root whose .task_lock is held by a live execution")
	}

	release()
	if held, err := execenv.EnvRootHeldByLiveExecution(envRoot); err != nil || held {
		t.Fatalf("probe after release = (%v, %v), want free", held, err)
	}
	rel, ok := d.reserveEnvRootForGC(envRoot)
	if !ok {
		t.Fatal("GC could not reserve an env root after its execution exited")
	}
	rel()
}

func TestReserveEnvRootForGC_AllowsRootWithoutTaskLock(t *testing.T) {
	t.Parallel()
	d := &Daemon{}
	envRoot := filepath.Join(t.TempDir(), "ws", "legacy")
	if err := os.MkdirAll(envRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	rel, ok := d.reserveEnvRootForGC(envRoot)
	if !ok {
		t.Fatal("a root that was never claimed (no .task_lock) must stay reclaimable")
	}
	rel()
	if _, err := os.Stat(filepath.Join(envRoot, ".task_lock")); !os.IsNotExist(err) {
		t.Fatalf("the probe must not create a .task_lock in an unclaimed root (stat err=%v)", err)
	}
}

// The quota trim path (upstream LRU eviction) goes through the same
// reservation: a held root survives an eviction attempt, and is reclaimed once
// its execution exits.
func TestEvictQuotaTaskDirSkipsRootHeldByAnotherProcess(t *testing.T) {
	t.Parallel()
	d := newGCTestDaemon(t, http.NotFoundHandler())
	taskDir := createTaskDir(t, d.cfg.WorkspacesRoot, "ws", "held-task", &execenv.GCMeta{
		Kind:        execenv.GCKindIssue,
		WorkspaceID: "ws",
	})
	writeFile(t, filepath.Join(taskDir, "workdir", "big.bin"), 4096)
	release := holdTaskLock(t, taskDir)

	report := ManualGCReport{}
	if _, evicted := d.evictQuotaTaskDir(t.Context(), taskDir, newGCRunContext(false, 1, &report), "quota"); evicted {
		t.Fatal("quota trim evicted a task dir held by another process")
	}
	if _, err := os.Stat(filepath.Join(taskDir, "workdir", "big.bin")); err != nil {
		t.Fatalf("held task content was removed: %v", err)
	}

	release()
	if _, evicted := d.evictQuotaTaskDir(t.Context(), taskDir, newGCRunContext(false, 1, &report), "quota"); !evicted {
		t.Fatal("quota trim did not reclaim the task dir after its execution exited")
	}
}
