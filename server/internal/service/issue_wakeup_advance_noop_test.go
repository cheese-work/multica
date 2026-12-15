package service

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12223: a deferred or held wakeup pass that leaves enabled, next_fire_at
// and last_error as they were must not rewrite the row.
func TestAdvanceIssueWakeupSkipsUnchangedRow(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	w := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 3600, Instruction: "once"})
	ctx := context.Background()
	next := pgtype.Timestamptz{Time: time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond), Valid: true}
	advance := func(next pgtype.Timestamptz, lastError string) {
		t.Helper()
		if err := f.q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{ID: w.ID, Enabled: true, NextFireAt: next, LastError: pgtype.Text{String: lastError, Valid: lastError != ""}}); err != nil {
			t.Fatal(err)
		}
	}
	xmin := func() string {
		var v string
		f.QueryRow(t, "SELECT xmin::text FROM issue_wakeup WHERE id=$1", w.ID).Scan(&v)
		return v
	}
	advance(next, "held")
	first := xmin()
	for i := 0; i < 3; i++ {
		advance(next, "held")
	}
	if got := xmin(); got != first {
		t.Fatalf("unchanged advance rewrote the row: xmin %s -> %s", first, got)
	}
	advance(next, "other reason")
	if got := xmin(); got == first {
		t.Fatal("changed last_error must still be written")
	}
	second := xmin()
	advance(pgtype.Timestamptz{Time: next.Time.Add(time.Minute), Valid: true}, "other reason")
	if got := xmin(); got == second {
		t.Fatal("changed next_fire_at must still be written")
	}
}
