package db

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/jackc/pgx/v5/pgtype"
)

// CHE-12441: on C00, ListNextTurnPREvents was still the top database load after
// CHE-12116. Each bridge tick read the whole issue_pr_event history (no index
// covered the waiting statuses) and hashed every agent-held issue for the
// notified arm, a full read of the wide issue heap. The query now walks the
// partial index idx_issue_pr_event_next_turn_pending and probes issue by
// primary key per notified event.

// The parts of ListNextTurnPREvents that CHE-12441 changed, each as it reads
// now and as origin/main had it.
var che12441Changes = []struct{ after, before string }{
	{after: "  AND e.status IN ('accepted', 'next_turn', 'notified')\n", before: ""},
	{
		after: `  AND NOT EXISTS (
      SELECT 1 FROM issue ci
      WHERE ci.id = e.issue_id
        AND (ci.status = 'cancelled'
             OR (ci.status NOT IN ('backlog', 'todo', 'in_progress', 'in_review', 'blocked', 'done')
                 AND EXISTS (
                     SELECT 1 FROM issue_status st
                     WHERE st.workspace_id = ci.workspace_id AND st.key = ci.status AND st.category = 'closed')))
      OFFSET 0)
`,
		before: "",
	},
	{
		after: `       OR (e.status = 'notified'
           AND EXISTS (
               SELECT 1 FROM issue i
               WHERE i.id = e.issue_id AND i.assignee_type IN ('agent', 'squad')
               OFFSET 0))`,
		before: `       OR (e.status = 'notified'
           AND e.issue_id IN (SELECT i.id FROM issue i WHERE i.assignee_type IN ('agent', 'squad')))`,
	},
}

// listNextTurnPREventsBeforeCHE12441 is the current statement with the
// CHE-12441 changes taken back out.
func listNextTurnPREventsBeforeCHE12441(t *testing.T) string {
	t.Helper()
	q := listNextTurnPREvents
	for _, c := range che12441Changes {
		if strings.Count(q, c.after) != 1 {
			t.Fatalf("ListNextTurnPREvents changed shape: %q not found once", c.after)
		}
		q = strings.Replace(q, c.after, c.before, 1)
	}
	if strings.Contains(q, "issue ci") || strings.Contains(q, "OFFSET 0))") {
		t.Fatalf("a CHE-12441 change is left in the statement before it:\n%s", q)
	}
	return q
}

func TestCHE12441ListNextTurnPREventsReadsOnlyPendingEvents(t *testing.T) {
	ctx, tx := oracleTx(t)
	seedNextTurnPlan(ctx, t, tx)
	jit := currentJITAboveCost(ctx, t, tx)
	before := listNextTurnPREventsBeforeCHE12441(t)
	midAt, midID := midCursor(ctx, t, tx)

	type cursor struct {
		name  string
		at    pgtype.Timestamptz
		id    pgtype.UUID
		limit int32
	}
	cursors := []cursor{
		{"all, cursor NULL", pgtype.Timestamptz{}, pgtype.UUID{}, 10000},
		{"batch, cursor NULL", pgtype.Timestamptz{}, pgtype.UUID{}, 100},
		{"batch, mid cursor", midAt, midID, 100},
	}
	argsOf := func(c cursor) []any { return []any{[]pgtype.UUID(nil), c.at, c.id, c.limit} }

	// Current statement, with the partial index.
	gotRows := map[string][]string{}
	gotStats := map[string]detailedExplainStats{}
	for _, c := range cursors {
		gotRows[c.name] = firstColumnUUIDs(ctx, t, tx, listNextTurnPREvents, argsOf(c)...)
		stats, raw, err := runDetailedExplain(ctx, tx, listNextTurnPREvents, argsOf(c)...)
		if err != nil {
			t.Fatal(err)
		}
		gotStats[c.name] = stats
		for _, rel := range stats.seqScans {
			if rel == "issue" || rel == "issue_pr_event" {
				t.Errorf("%s: plan reads %s in full\n%s", c.name, rel, raw)
			}
		}
		if !containsString(stats.indexes, "idx_issue_pr_event_next_turn_pending") {
			t.Errorf("%s: plan does not use idx_issue_pr_event_next_turn_pending (indexes %v)", c.name, stats.indexes)
		}
		if !containsString(stats.indexes, "issue_pkey") {
			t.Errorf("%s: notified arm does not probe issue by primary key (indexes %v)", c.name, stats.indexes)
		}
		if stats.totalCost >= jit {
			t.Errorf("%s: total cost %.0f >= jit_above_cost %.0f", c.name, stats.totalCost, jit)
		}
	}

	// MarkStartedPREventsDelivered reads the same waiting events: it must not
	// read the event history in full either.
	if plan := plainPlan(ctx, t, tx, markStartedPREventsDelivered); strings.Contains(plan, "Seq Scan on issue_pr_event") {
		t.Errorf("MarkStartedPREventsDelivered reads issue_pr_event in full\n%s", plan)
	}
	// The once-per-walk retirement of merged or closed PRs' events reads only
	// the waiting events too.
	if plan := plainPlan(ctx, t, tx, retireClosedPRActionEvents); strings.Contains(plan, "Seq Scan on issue_pr_event") || !strings.Contains(plan, "idx_issue_pr_event_next_turn_pending") {
		t.Errorf("RetireClosedPRActionEvents does not read through idx_issue_pr_event_next_turn_pending\n%s", plan)
	}

	// The statement before CHE-12441, as origin/main ran it: no pending-event
	// index. DROP INDEX is transactional; the rollback restores it.
	if _, err := tx.Exec(ctx, "DROP INDEX idx_issue_pr_event_next_turn_pending"); err != nil {
		t.Fatal(err)
	}
	for _, c := range cursors {
		wantRows := firstColumnUUIDs(ctx, t, tx, before, argsOf(c)...)
		if len(wantRows) == 0 {
			t.Fatalf("%s: fixture selects no events", c.name)
		}
		if strings.Join(gotRows[c.name], ",") != strings.Join(wantRows, ",") {
			t.Fatalf("%s: rows differ from the statement before CHE-12441\n got %d: %v\nwant %d: %v", c.name, len(gotRows[c.name]), gotRows[c.name], len(wantRows), wantRows)
		}
		old, _, err := runDetailedExplain(ctx, tx, before, argsOf(c)...)
		if err != nil {
			t.Fatal(err)
		}
		got := gotStats[c.name]
		t.Logf("%s: before rows=%d buffers=%d examined=%.0f cost=%.0f ms=%.2f seq=%v", c.name, len(wantRows), old.buffers, old.rowsExamined, old.totalCost, old.executionMs, old.seqScans)
		t.Logf("%s: after  rows=%d buffers=%d examined=%.0f cost=%.0f ms=%.2f seq=%v", c.name, len(gotRows[c.name]), got.buffers, got.rowsExamined, got.totalCost, got.executionMs, got.seqScans)
		// Negative control: the old form still reads both tables in full here.
		if !containsString(old.seqScans, "issue") || !containsString(old.seqScans, "issue_pr_event") {
			t.Errorf("%s: the statement before CHE-12441 no longer reads issue and issue_pr_event in full (%v); the fixture lost the C00 shape", c.name, old.seqScans)
		}
		if got.buffers >= old.buffers {
			t.Errorf("%s: %d shared buffers, the statement before CHE-12441 read %d: want fewer", c.name, got.buffers, old.buffers)
		}
		if got.rowsExamined >= old.rowsExamined {
			t.Errorf("%s: %.0f rows examined, the statement before CHE-12441 examined %.0f: want fewer", c.name, got.rowsExamined, old.rowsExamined)
		}
	}
}

// reindexPendingPREvents rebuilds idx_issue_pr_event_next_turn_pending inside
// the caller's transaction. Tests in this package seed waiting PR events and
// roll back, so until autovacuum runs the partial index also holds their dead
// entries (CI: 830 TIDs for 200 live events). A bitmap scan returns them all,
// and they count as rows examined: the CHE-12333 pattern. A plan fixture that
// bounds rows or buffers calls this after its seed. The rollback restores the
// old index.
func reindexPendingPREvents(ctx context.Context, t *testing.T, tx pgx.Tx) {
	t.Helper()
	if _, err := tx.Exec(ctx, "REINDEX INDEX idx_issue_pr_event_next_turn_pending"); err != nil {
		t.Fatalf("reindex idx_issue_pr_event_next_turn_pending: %v", err)
	}
}
