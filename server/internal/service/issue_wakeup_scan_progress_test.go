package service

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12223: a pass no longer stamps updated_at on each visited rule, so scan
// progress must carry across capped passes: later rules are reached and a rule
// whose input changed fires.
func TestWakeupCappedPassesReachEveryRule(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	ws := parseTestUUID(t, f.WorkspaceID)
	const idle = 3 * wakeupTickBatch
	idleConditionRules(t, f, s, agent, idle)

	// The rule that changes sits newest in scan order, behind every idle rule.
	w := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "event", Instruction: "changes",
		Condition: condition(t, map[string]any{"type": "issue_field", "field": "status", "value": "blocked"})})
	f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second', updated_at=now() WHERE id=$1", w.ID)

	seen := map[string]int{}
	pass := func() {
		t.Helper()
		// Keep every idle rule due, as a held rule that stays unchanged is:
		// only scan order decides which of them a capped pass reaches.
		// updated_at is restored too: an unchanged row keeps its place in the
		// updated_at order, so it cannot be what rotates the scan.
		f.Exec(t, `UPDATE issue_wakeup w SET next_fire_at=now()-interval '1 second', updated_at=now()-interval '1 hour'+o.n*interval '1 millisecond'
			FROM (SELECT id, row_number() OVER (ORDER BY id) AS n FROM issue_wakeup WHERE workspace_id=$1 AND instruction='never') o
			WHERE w.id=o.id`, f.WorkspaceID)
		err := s.tickWith(context.Background(), []pgtype.UUID{ws}, tickLimits{
			budget:         300 * time.Millisecond,
			beforeDispatch: func(r db.IssueWakeup) { seen[util.UUIDToString(r.ID)]++; time.Sleep(15 * time.Millisecond) },
		})
		if err != nil && !isLockTimeout(err) {
			t.Fatal(err)
		}
	}
	// Each pass reaches a few dozen rules; without scan progress the same
	// first rules would repeat forever, and without a renewed cursor the tail
	// would starve after the first rotation. Run until every idle rule was
	// dispatched in two full rotations.
	rotations := func(n int) bool {
		got := 0
		for _, c := range seen {
			if c >= n {
				got++
			}
		}
		return got >= idle
	}
	for i := 0; i < 150 && !rotations(2); i++ {
		pass()
	}
	if !rotations(2) {
		t.Fatalf("capped passes did not dispatch all %d idle rules twice: scan progress is not kept or not renewed", idle)
	}
	f.Exec(t, `UPDATE issue SET status='blocked', revision=revision+1 WHERE id=$1`, issue)
	for i := 0; i < 40 && wakeRuns(t, f, w.ID) == 0; i++ {
		pass()
	}
	if n := wakeRuns(t, f, w.ID); n != 1 {
		t.Fatalf("changed rule runs = %d, want 1", n)
	}
}
