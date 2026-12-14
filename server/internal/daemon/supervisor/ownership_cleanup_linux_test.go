//go:build linux

package supervisor

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

func newCleanupTestSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	sup, err := New(Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 4})
	if err != nil {
		t.Fatal(err)
	}
	return sup
}

// A generation holds the cleanup lease only while it is alone, and no other
// generation is admitted until the lease is released.
func TestCleanupLeaseExcludesAdmissionOfAnotherGeneration(t *testing.T) {
	sup := newCleanupTestSupervisor(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	old := startOwnershipPeer(t, ctx, sup, "gen-old")

	granted, reason, err := old.client.AcquireCleanup(ctx)
	if err != nil || !granted {
		t.Fatalf("sole generation was refused the lease: granted=%v reason=%q err=%v", granted, reason, err)
	}

	// The candidate connects while the lease is held: it must not be admitted.
	workerSide, supervisorSide, err := NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	defer workerSide.Close()
	served := make(chan error, 1)
	go func() { served <- sup.ServeWorkerBudget(ctx, "gen-new", 1, supervisorSide) }()
	select {
	case err := <-served:
		if !errors.Is(err, ErrCleanupInProgress) {
			t.Fatalf("candidate admitted during cleanup or failed oddly: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("candidate was neither admitted nor refused")
	}
	if u := sup.Ownership().Union(sup.Budget(), "gen-old"); len(u.Generations) != 0 {
		t.Fatalf("refused candidate is visible as a generation: %+v", u)
	}

	if err := old.client.ReleaseCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	next := startOwnershipPeer(t, ctx, sup, "gen-new-2")
	if u, err := next.client.OwnershipUnion(ctx); err != nil || len(u.Generations) != 1 {
		t.Fatalf("candidate not admitted after release: %+v, %v", u, err)
	}
}

// With a peer open, or its facts unknown, cleanup is refused with a reason.
func TestCleanupLeaseRefusedWhileAnotherGenerationIsOpen(t *testing.T) {
	sup := newCleanupTestSupervisor(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	old := startOwnershipPeer(t, ctx, sup, "gen-old")
	next := startOwnershipPeer(t, ctx, sup, "gen-new")

	for _, p := range []*ownershipPeer{old, next} {
		granted, reason, err := p.client.AcquireCleanup(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if granted || reason == "" {
			t.Fatalf("lease granted with two generations open (granted=%v reason=%q)", granted, reason)
		}
	}
}

// A holder that dies releases the lease with its connection.
func TestCleanupLeaseReleasedWhenHolderDisconnects(t *testing.T) {
	sup := newCleanupTestSupervisor(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	holder := startOwnershipPeer(t, ctx, sup, "gen-holder")
	if granted, _, err := holder.client.AcquireCleanup(ctx); err != nil || !granted {
		t.Fatalf("lease: %v %v", granted, err)
	}
	holder.client.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := sup.Ownership().Open("gen-other", nil); err == nil {
			if granted, reason := sup.Ownership().AcquireCleanup(sup.Budget(), "gen-other"); !granted {
				t.Fatalf("admitted after the holder left but lease refused: %s", reason)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("lease outlived its holder's connection")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A worker that loses its channel mid-deletion is still deleting. Its lease
// must outlive the connection until its process is gone, and no peer may be
// admitted before then.
func TestCleanupLeaseHeldAfterDisconnectUntilWorkerProcessExits(t *testing.T) {
	sup := newCleanupTestSupervisor(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// A real worker process the supervisor can observe.
	proc := exec.Command("sleep", "60")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { _ = proc.Wait(); close(gone) }()
	t.Cleanup(func() { _ = proc.Process.Kill(); <-gone })

	workerSide, supervisorSide, err := NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	defer supervisorSide.Close()
	served := make(chan error, 1)
	go func() { served <- sup.ServeWorkerBudgetUntilGone(ctx, "gen-holder", 1, supervisorSide, gone) }()
	client := NewServiceClient(workerSide, "gen-holder", 1)
	client.Start()
	if granted, reason, err := client.AcquireCleanup(ctx); err != nil || !granted {
		t.Fatalf("lease: granted=%v reason=%q err=%v", granted, reason, err)
	}

	// The channel drops while the process is still alive and deleting.
	client.Close()
	<-served

	if err := sup.Ownership().Open("gen-peer", nil); !errors.Is(err, ErrCleanupInProgress) {
		t.Fatalf("peer admitted while the lease holder's process is alive: %v", err)
	}

	// Once the worker process is gone the lease is released.
	_ = proc.Process.Kill()
	<-gone
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := sup.Ownership().Open("gen-peer", nil)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lease outlived the worker process: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
