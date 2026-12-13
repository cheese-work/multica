package supervisor

import (
	"errors"
	"reflect"
	"sort"
	"sync"
	"testing"
)

type signalSink struct {
	mu   sync.Mutex
	got  []ControlSignal
	fail error
}

func (s *signalSink) deliver(sig ControlSignal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.got = append(s.got, sig)
	return nil
}

func newOwnershipFixture(t *testing.T) (*AdmissionBudget, *OwnershipRegistry) {
	t.Helper()
	return NewAdmissionBudget(BudgetConfig{MaxConcurrentTasks: 8}), NewOwnershipRegistry()
}

func commit(t *testing.T, b *AdmissionBudget, gen string, ids ...string) {
	t.Helper()
	res, ok := b.Reserve(gen, len(ids))
	if !ok {
		t.Fatalf("reserve for %s", gen)
	}
	specs := make([]BudgetTaskSpec, 0, len(ids))
	for _, id := range ids {
		specs = append(specs, BudgetTaskSpec{TaskID: id})
	}
	if _, err := b.CommitClaim(gen, res.ID, specs); err != nil {
		t.Fatal(err)
	}
}

func sorted(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}

func TestOwnershipUnionAloneIsCompleteAndEmpty(t *testing.T) {
	b, r := newOwnershipFixture(t)
	r.Open("gen-a", nil)
	u := r.Union(b, "gen-a")
	if !u.Complete || len(u.Generations) != 0 || len(u.TaskIDs) != 0 {
		t.Fatalf("a lone generation must see an empty complete union, got %+v", u)
	}
}

// A generation that is connected but has published nothing is not an empty
// set: its facts are unknown, so the union must not claim to be complete.
func TestOwnershipUnionWithholdsCompletenessUntilPeerPublishes(t *testing.T) {
	b, r := newOwnershipFixture(t)
	r.Open("gen-a", nil)
	r.Open("gen-b", nil)
	commit(t, b, "gen-b", "task-b")

	u := r.Union(b, "gen-a")
	if u.Complete {
		t.Fatalf("union without a peer snapshot must be incomplete: %+v", u)
	}
	if !reflect.DeepEqual(u.Generations, []string{"gen-b"}) || !reflect.DeepEqual(u.TaskIDs, []string{"task-b"}) {
		t.Fatalf("incomplete union must still report what is known: %+v", u)
	}

	if err := r.Publish("gen-b", OwnershipFacts{Seq: 1, Complete: true}); err != nil {
		t.Fatal(err)
	}
	if u := r.Union(b, "gen-a"); !u.Complete {
		t.Fatalf("union must complete once the peer publishes a complete snapshot: %+v", u)
	}
}

func TestOwnershipUnionIncompleteWhenPeerReportsUncertainCleanup(t *testing.T) {
	b, r := newOwnershipFixture(t)
	r.Open("gen-a", nil)
	r.Open("gen-b", nil)
	if err := r.Publish("gen-b", OwnershipFacts{Seq: 1, Complete: false}); err != nil {
		t.Fatal(err)
	}
	if u := r.Union(b, "gen-a"); u.Complete {
		t.Fatalf("uncertain cleanup must keep the union incomplete: %+v", u)
	}
	if err := r.Publish("gen-b", OwnershipFacts{Seq: 2, Complete: true}); err != nil {
		t.Fatal(err)
	}
	if u := r.Union(b, "gen-a"); !u.Complete {
		t.Fatalf("a later complete snapshot must clear the uncertainty: %+v", u)
	}
}

// A peer's claim that has been sent but not committed may have created
// dispatched tasks nobody here has heard about yet.
func TestOwnershipUnionIncompleteWhilePeerClaimInFlight(t *testing.T) {
	b, r := newOwnershipFixture(t)
	r.Open("gen-a", nil)
	r.Open("gen-b", nil)
	if err := r.Publish("gen-b", OwnershipFacts{Seq: 1, Complete: true}); err != nil {
		t.Fatal(err)
	}
	res, ok := b.Reserve("gen-b", 1)
	if !ok {
		t.Fatal("reserve")
	}
	u := r.Union(b, "gen-a")
	if u.Complete || u.ClaimsInFlight != 1 {
		t.Fatalf("peer reservation must report a claim in flight: %+v", u)
	}
	b.Abandon("gen-b", res.ID)
	if u := r.Union(b, "gen-a"); !u.Complete || u.ClaimsInFlight != 0 {
		t.Fatalf("settled claim must clear the in-flight state: %+v", u)
	}
}

func TestOwnershipUnionExcludesCallerAndForgetsClosedGenerations(t *testing.T) {
	b, r := newOwnershipFixture(t)
	r.Open("gen-a", nil)
	r.Open("gen-b", nil)
	_ = r.Publish("gen-b", OwnershipFacts{Seq: 1, Complete: true})
	commit(t, b, "gen-a", "task-a")
	commit(t, b, "gen-b", "task-b1", "task-b2")

	if got := sorted(r.Union(b, "gen-a").TaskIDs); !reflect.DeepEqual(got, []string{"task-b1", "task-b2"}) {
		t.Fatalf("union for gen-a = %v", got)
	}
	if got := sorted(r.Union(b, "gen-b").TaskIDs); !reflect.DeepEqual(got, []string{"task-a"}) {
		t.Fatalf("union for gen-b = %v", got)
	}

	r.Close("gen-b")
	b.ReleaseGeneration("gen-b")
	if u := r.Union(b, "gen-a"); !u.Complete || len(u.TaskIDs) != 0 || len(u.Generations) != 0 {
		t.Fatalf("closed generation must leave the union: %+v", u)
	}
}

func TestOwnershipPublishRejectsStaleSequence(t *testing.T) {
	_, r := newOwnershipFixture(t)
	r.Open("gen-b", nil)
	if err := r.Publish("gen-b", OwnershipFacts{Seq: 2, Complete: true}); err != nil {
		t.Fatal(err)
	}
	if err := r.Publish("gen-b", OwnershipFacts{Seq: 2, Complete: false}); !errors.Is(err, ErrStaleSequence) {
		t.Fatalf("replayed sequence must be rejected, got %v", err)
	}
	if err := r.Publish("gen-unknown", OwnershipFacts{Seq: 1}); err == nil {
		t.Fatal("publish for an unopened generation must fail")
	}
}

func TestOwnershipRouteDeliversToOwnerOnly(t *testing.T) {
	b, r := newOwnershipFixture(t)
	a, owner := &signalSink{}, &signalSink{}
	r.Open("gen-a", a.deliver)
	r.Open("gen-b", owner.deliver)
	commit(t, b, "gen-a", "task-a")
	commit(t, b, "gen-b", "task-b")
	sig := ControlSignal{Kind: SignalTaskTerminal, TaskID: "task-b"}

	res := r.Route(b, "gen-a", sig)
	if res.Local || !res.Delivered || res.Owner != "gen-b" {
		t.Fatalf("route result = %+v", res)
	}
	if len(a.got) != 0 || !reflect.DeepEqual(owner.got, []ControlSignal{sig}) {
		t.Fatalf("signal must reach only its owner: caller=%v owner=%v", a.got, owner.got)
	}

	if res := r.Route(b, "gen-a", ControlSignal{Kind: SignalTaskSupplement, TaskID: "task-a"}); !res.Local || res.Delivered {
		t.Fatalf("caller-owned task must stay local: %+v", res)
	}
	if res := r.Route(b, "gen-a", ControlSignal{Kind: SignalTaskTerminal, TaskID: "task-none"}); res.Local || res.Delivered || res.Owner != "" {
		t.Fatalf("unowned task must route nowhere: %+v", res)
	}
}

func TestOwnershipRouteReportsDeliveryFailure(t *testing.T) {
	b, r := newOwnershipFixture(t)
	owner := &signalSink{fail: errors.New("socket closed")}
	r.Open("gen-a", nil)
	r.Open("gen-b", owner.deliver)
	commit(t, b, "gen-b", "task-b")
	res := r.Route(b, "gen-a", ControlSignal{Kind: SignalTaskTerminal, TaskID: "task-b"})
	if res.Delivered || res.Owner != "gen-b" || res.Error == "" {
		t.Fatalf("failed delivery must be reported, not hidden: %+v", res)
	}
}
