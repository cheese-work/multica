//go:build linux

package supervisor

import (
	"context"
	"reflect"
	"testing"
	"time"
)

type ownershipPeer struct {
	client  *ServiceClient
	signals chan ControlSignal
}

// startOwnershipPeer serves one generation over a real socketpair, exactly as
// the supervisor serves a worker.
func startOwnershipPeer(t *testing.T, ctx context.Context, sup *Supervisor, gen string) *ownershipPeer {
	t.Helper()
	workerSide, supervisorSide, err := NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- sup.ServeWorkerBudget(ctx, gen, 1, supervisorSide) }()
	client := NewServiceClient(workerSide, gen, 1)
	signals := make(chan ControlSignal, 4)
	client.SetSignalHandler(func(sig ControlSignal) { signals <- sig })
	client.Start()
	t.Cleanup(func() {
		client.Close()
		<-served
		supervisorSide.Close()
	})
	// ServeWorkerBudget registers the generation on its own goroutine, so a
	// returned helper does not yet mean the generation is open. The serve loop
	// registers before it reads requests, so a completed round trip proves it.
	if _, err := client.OwnershipUnion(ctx); err != nil {
		t.Fatalf("generation %q was not admitted: %v", gen, err)
	}
	return &ownershipPeer{client: client, signals: signals}
}

func TestOwnershipServicesOverSocketpair(t *testing.T) {
	sup, err := New(Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 4})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	old := startOwnershipPeer(t, ctx, sup, "gen-old")
	next := startOwnershipPeer(t, ctx, sup, "gen-new")

	// The old generation runs a task.
	res, ok, err := old.client.Reserve(ctx, 1)
	if err != nil || !ok || res.GrantedSlots != 1 {
		t.Fatalf("reserve: %+v %v %v", res, ok, err)
	}
	if _, err := old.client.CommitClaim(ctx, res.ID, []BudgetTaskSpec{{TaskID: "task-old"}}); err != nil {
		t.Fatal(err)
	}

	// Before the old generation publishes, the new one must not see a complete union.
	u, err := next.client.OwnershipUnion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.Complete || !reflect.DeepEqual(u.TaskIDs, []string{"task-old"}) {
		t.Fatalf("union before publish = %+v", u)
	}
	if err := old.client.PublishOwnership(ctx, OwnershipFacts{Seq: 1, Complete: true}); err != nil {
		t.Fatal(err)
	}
	if u, err = next.client.OwnershipUnion(ctx); err != nil || !u.Complete {
		t.Fatalf("union after publish = %+v, %v", u, err)
	}
	if err := old.client.PublishOwnership(ctx, OwnershipFacts{Seq: 1, Complete: true}); err == nil {
		t.Fatal("replayed ownership sequence must be refused")
	}

	// A signal for the old task, sent by the new generation, reaches only the owner.
	want := ControlSignal{Kind: SignalTaskTerminal, TaskID: "task-old"}
	route, err := next.client.RouteSignal(ctx, want)
	if err != nil || !route.Delivered || route.Owner != "gen-old" {
		t.Fatalf("route = %+v, %v", route, err)
	}
	select {
	case got := <-old.signals:
		if got != want {
			t.Fatalf("owner got %+v, want %+v", got, want)
		}
	case <-ctx.Done():
		t.Fatal("owner never received the signal")
	}
	select {
	case got := <-next.signals:
		t.Fatalf("non-owner received %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	if route, err := old.client.RouteSignal(ctx, want); err != nil || !route.Local {
		t.Fatalf("owner routing its own task must stay local: %+v, %v", route, err)
	}
}
