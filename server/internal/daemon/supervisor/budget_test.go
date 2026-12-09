package supervisor

import (
	"errors"
	"testing"
)

func TestAdmissionBudgetContentionDMReserveAndCapShrink(t *testing.T) {
	t.Parallel()

	b := NewAdmissionBudget(BudgetConfig{
		MaxConcurrentTasks: 4,
		ReservedChatSlots:  2,
	})

	// Worker 1 reserves 2 slots and commits 2 non-DM issue tasks.
	r1, ok := b.Reserve("gen-1", 2)
	if !ok || r1.GrantedSlots != 2 || r1.MaxNonDMTasks == nil || *r1.MaxNonDMTasks != 2 {
		t.Fatalf("r1 = %+v, ok=%v; want granted=2 maxNonDM=2", r1, ok)
	}
	if _, err := b.CommitClaim("gen-1", r1.ID, []BudgetTaskSpec{
		{TaskID: "issue-1", IsNonDM: true},
		{TaskID: "issue-2", IsNonDM: true},
	}); err != nil {
		t.Fatalf("CommitClaim gen-1: %v", err)
	}

	// Worker 2 reserves against the same budget: 2 total slots remain, but 0 non-DM slots remain.
	r2, ok := b.Reserve("gen-2", 2)
	if !ok || r2.GrantedSlots != 2 || r2.MaxNonDMTasks == nil || *r2.MaxNonDMTasks != 0 {
		t.Fatalf("r2 = %+v, ok=%v; want granted=2 maxNonDM=0", r2, ok)
	}
	// Local non-DM reservation shares the same budget and must be refused when DM reserve is full.
	if err := b.ReserveLocal("gen-2", "local-issue", true); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("ReserveLocal non-DM with 0 non-DM budget = %v, want ErrBudgetExhausted", err)
	}
	// DM task still fits in the reserved slot.
	if _, err := b.CommitClaim("gen-2", r2.ID, []BudgetTaskSpec{
		{TaskID: "dm-1", IsNonDM: false},
	}); err != nil {
		t.Fatalf("CommitClaim gen-2 DM: %v", err)
	}

	// Shrink cap from 4 to 2 while 3 tasks are active (issue-1, issue-2, dm-1):
	// existing tasks are NOT killed, and new slots are forbidden until running drops below 2.
	if err := b.SetMaxConcurrentTasks(2); err != nil {
		t.Fatalf("SetMaxConcurrentTasks(2): %v", err)
	}
	if _, ok := b.Reserve("gen-2", 1); ok {
		t.Fatal("Reserve succeeded while active=3 >= shrunk max=2")
	}
	// Park issue-1, then try to resume while 2 others (issue-2, dm-1) still fill shrunk cap=2.
	if err := b.ParkTask("gen-1", "issue-1"); err != nil {
		t.Fatalf("ParkTask: %v", err)
	}
	if err := b.ResumeTask("gen-1", "issue-1"); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("ResumeTask above shrunk cap = %v, want ErrBudgetExhausted", err)
	}

	// Release dm-1 (active non-parked drops from 2 to 1 < 2): now issue-1 can resume,
	// or a new claim of 1 fits without exceeding 2.
	b.ReleaseTask("gen-2", "dm-1")
	if err := b.ResumeTask("gen-1", "issue-1"); err != nil {
		t.Fatalf("ResumeTask after active dropped under cap: %v", err)
	}
	if _, ok := b.Reserve("gen-2", 1); ok {
		t.Fatal("Reserve succeeded while resumed issue-1 + issue-2 == 2")
	}

	// Crash of gen-1 frees both gen-1 tasks immediately.
	b.ReleaseGeneration("gen-1")
	r3, ok := b.Reserve("gen-2", 2)
	if !ok || r3.GrantedSlots != 2 {
		t.Fatalf("after ReleaseGeneration, Reserve = %+v, ok=%v; want granted=2", r3, ok)
	}
	b.Abandon("gen-2", r3.ID)
	snap := b.Snapshot()
	if snap.ActiveNonParked != 0 || snap.ReservedSlots != 0 {
		t.Fatalf("unexpected final snapshot after abandon: %+v", snap)
	}
}
