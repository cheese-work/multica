//go:build linux

package supervisor

import (
	"context"
	"errors"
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
