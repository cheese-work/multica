package service

import (
	"context"
	"testing"
	"time"
)

func TestOverdueRunSignalOncePerICTDay(t *testing.T) {
	f, _, issue, _ := conditionFixture(t)
	ctx := context.Background()
	f.Exec(t, `UPDATE issue SET status='in_progress', due_date='2026-12-03' WHERE id=$1`, issue)
	record := func(now time.Time) {
		t.Helper()
		tx, err := f.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := recordOverdueRun(ctx, f.q.WithTx(tx), issue, now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	record(time.Date(2026, 12, 4, 16, 59, 0, 0, time.UTC))
	record(time.Date(2026, 12, 4, 16, 59, 30, 0, time.UTC))
	record(time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC))
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='overdue_run'`, issue); n != 2 {
		t.Fatalf("overdue signals = %d, want 2", n)
	}
	f.Exec(t, `UPDATE issue SET due_date=NULL WHERE id=$1`, issue)
	record(time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC))
	f.Exec(t, `UPDATE issue SET due_date='2026-12-10' WHERE id=$1`, issue)
	record(time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC))
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='overdue_run'`, issue); n != 2 {
		t.Fatalf("unexpected signal for null/future due date: %d", n)
	}
}
