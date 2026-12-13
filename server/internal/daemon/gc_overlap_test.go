package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// overlapOwnership is the supervisor's ownership service as one worker
// generation sees it. The embedded DaemonBudget is never called.
type overlapOwnership struct {
	DaemonBudget
	mu    sync.Mutex
	union supervisor.OwnershipUnion
	err   error
}

func (o *overlapOwnership) set(union supervisor.OwnershipUnion, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.union, o.err = union, err
}

func (o *overlapOwnership) OwnershipUnion(context.Context) (supervisor.OwnershipUnion, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.union, o.err
}

func (o *overlapOwnership) PublishOwnership(context.Context, supervisor.OwnershipFacts) error {
	return nil
}

func (o *overlapOwnership) RouteSignal(context.Context, supervisor.ControlSignal) (supervisor.RouteResult, error) {
	return supervisor.RouteResult{}, nil
}

func (o *overlapOwnership) SetSignalHandler(func(supervisor.ControlSignal)) {}

// AcquireCleanup grants the lease exactly when the supervisor would: no other
// generation, complete facts.
func (o *overlapOwnership) AcquireCleanup(context.Context) (bool, string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return false, "", o.err
	}
	if len(o.union.Generations) > 0 || !o.union.Complete {
		return false, "overlap", nil
	}
	return true, "", nil
}

func (o *overlapOwnership) ReleaseCleanup(context.Context) error { return nil }

// Destructive GC must not run while another worker generation is open or the
// supervisor cannot prove the overlap is over, and must resume once it is.
func TestRunGC_SuppressedDuringGenerationOverlap(t *testing.T) {
	t.Parallel()
	d := newGCTestDaemon(t, http.NewServeMux())
	d.cfg.GCOrphanTTL = time.Hour
	ownership := &overlapOwnership{}
	d.cfg.WorkerMode = true
	d.cfg.BudgetClient = ownership

	taskDir := createTaskDir(t, d.cfg.WorkspacesRoot, "ws1", "orphan-0a1b2c3d", nil)
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(taskDir, old, old); err != nil {
		t.Fatal(err)
	}
	exists := func() bool { _, err := os.Stat(taskDir); return err == nil }

	for name, tc := range map[string]struct {
		union supervisor.OwnershipUnion
		err   error
	}{
		"drainer is still open":   {union: supervisor.OwnershipUnion{Complete: true, Generations: []string{"gen-old"}}},
		"peer facts incomplete":   {union: supervisor.OwnershipUnion{Complete: false}},
		"supervisor unreachable":  {err: errors.New("supervisor gone")},
		"peer claim still in air": {union: supervisor.OwnershipUnion{Complete: false, ClaimsInFlight: 1}},
	} {
		ownership.set(tc.union, tc.err)
		d.runGC(context.Background())
		if !exists() {
			t.Fatalf("%s: GC removed a task dir during overlap", name)
		}
	}

	ownership.set(supervisor.OwnershipUnion{Complete: true}, nil)
	d.runGC(context.Background())
	if exists() {
		t.Fatal("GC did not resume after the other generation exited")
	}
}

// A cleanup-unconfirmed generation cannot prove it knows every root it owns.
func TestRunGC_SuppressedWhileCleanupUnconfirmed(t *testing.T) {
	t.Parallel()
	d := newGCTestDaemon(t, http.NewServeMux())
	d.cfg.GCOrphanTTL = time.Hour
	d.cleanupUnconfirmed.Store(true)

	taskDir := createTaskDir(t, d.cfg.WorkspacesRoot, "ws1", "orphan-0a1b2c3d", nil)
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(taskDir, old, old); err != nil {
		t.Fatal(err)
	}
	d.runGC(context.Background())
	if _, err := os.Stat(taskDir); err != nil {
		t.Fatalf("GC removed a task dir while cleanup was unconfirmed: %v", err)
	}
}

// Manual storage cleanup is destructive too and follows the same rule.
func TestCleanStorage_SuppressedDuringGenerationOverlap(t *testing.T) {
	t.Parallel()
	d := newGCTestDaemon(t, http.NewServeMux())
	ownership := &overlapOwnership{union: supervisor.OwnershipUnion{Complete: true, Generations: []string{"gen-old"}}}
	d.cfg.WorkerMode = true
	d.cfg.BudgetClient = ownership

	taskDir := createTaskDir(t, d.cfg.WorkspacesRoot, "ws1", "orphan-0a1b2c3d", nil)
	resp, err := d.CleanStorage(context.Background(), StorageCleanRequest{Mode: "delete", TargetPaths: []string{taskDir}, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Errors) == 0 || resp.TotalItems != 0 {
		t.Fatalf("cleanup was not refused: %+v", resp)
	}
	if _, err := os.Stat(taskDir); err != nil {
		t.Fatalf("task dir removed during overlap: %v", err)
	}
}

// The repo cache's own lock directory is not a workspace and survives repo pruning.
func TestRunGC_KeepsRepoCacheLockDir(t *testing.T) {
	t.Parallel()
	d := newGCTestDaemon(t, http.NewServeMux())
	lockDir := filepath.Join(d.cfg.WorkspacesRoot, reposDirName, ".locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	d.runGC(context.Background())
	if _, err := os.Stat(lockDir); err != nil {
		t.Fatalf("GC removed the repo cache lock dir: %v", err)
	}
}
