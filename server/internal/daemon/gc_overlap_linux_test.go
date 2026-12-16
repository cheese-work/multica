//go:build linux

package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// A candidate generation that connects while GC is deleting must wait: the
// supervisor admits no generation between GC's overlap check and its deletion.
// Real supervisor, real socketpairs, real GC over real task directories.
func TestRunGC_CandidateNotAdmittedDuringDestructiveOperation(t *testing.T) {
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 4})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	connect := func(gen string) (*supervisor.ServiceClient, <-chan error) {
		workerSide, supervisorSide, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() { served <- sup.ServeWorkerBudget(ctx, gen, 1, supervisorSide) }()
		client := supervisor.NewServiceClient(workerSide, gen, 1)
		client.Start()
		t.Cleanup(func() { client.Close(); supervisorSide.Close() })
		return client, served
	}

	d := newGCTestDaemon(t, http.NewServeMux())
	d.cfg.GCOrphanTTL = time.Hour
	d.cfg.WorkerMode = true
	active, _ := connect("gen-active")
	d.cfg.BudgetClient = active

	old := time.Now().Add(-48 * time.Hour)
	mkOrphan := func(name string) string {
		dir := createTaskDir(t, d.cfg.WorkspacesRoot, "ws1", name, nil)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	first := mkOrphan("orphan-0a1b2c3d")
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	// Hold GC inside its first destructive operation and connect a candidate.
	atOperation := make(chan struct{})
	proceed := make(chan struct{})
	d.gcLeaseHook = func(phase string) {
		if phase == "task-dir" {
			select {
			case atOperation <- struct{}{}:
				<-proceed
			default:
			}
		}
	}
	gcDone := make(chan struct{})
	go func() { defer close(gcDone); d.runGC(ctx) }()
	select {
	case <-atOperation:
	case <-ctx.Done():
		t.Fatal("GC never reached a destructive operation")
	}
	_, candidateServed := connect("gen-candidate")
	select {
	case err := <-candidateServed:
		if !errors.Is(err, supervisor.ErrCleanupInProgress) {
			t.Fatalf("candidate was admitted mid-deletion or failed oddly: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("candidate was neither admitted nor refused")
	}
	close(proceed)
	<-gcDone
	if exists(first) {
		t.Fatal("GC did not finish its deletion")
	}

	// The lease is gone: the candidate is admitted, and from then on GC pauses
	// and keeps a root it would otherwise remove.
	deadline := time.Now().Add(10 * time.Second)
	var candidate *supervisor.ServiceClient
	var candidateDone <-chan error
	for {
		c, served := connect("gen-candidate-2")
		if u, err := c.OwnershipUnion(ctx); err == nil && len(u.Generations) == 1 {
			candidate, candidateDone = c, served
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("candidate not admitted after GC released the lease")
		}
	}
	second := mkOrphan("orphan-1b2c3d4e")
	d.gcLeaseHook = nil
	d.runGC(ctx)
	if !exists(second) {
		t.Fatal("GC removed a root while another generation was open")
	}

	// The drainer exits; the next cycle resumes.
	candidate.Close()
	<-candidateDone
	deadline = time.Now().Add(10 * time.Second)
	for exists(second) {
		d.runGC(ctx)
		if time.Now().After(deadline) {
			t.Fatal("GC did not resume after the other generation exited")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
