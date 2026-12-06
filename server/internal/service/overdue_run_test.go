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

func TestOverdueWakeupAndPreflight(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	ctx := context.Background()
	f.Exec(t, `UPDATE issue SET status='in_progress', due_date='2000-01-01' WHERE id=$1`, issue)
	// A preview must not create an activity outside the enqueue transaction.
	if err := guardIssueRunAllowed(readOnlyRunBudget(ctx), f.q, issue, OriginDerived, RunTarget{}); err != nil {
		t.Fatal(err)
	}
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='overdue_run'`, issue); n != 0 {
		t.Fatalf("preflight recorded %d signals", n)
	}
	w := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 1, Instruction: "Check overdue issue"})
	wakeTick(t, f, s, w.ID)
	if n := wakeRuns(t, f, w.ID); n != 1 {
		t.Fatalf("wakeup runs = %d", n)
	}
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='overdue_run'`, issue); n != 1 {
		t.Fatalf("wakeup signals = %d", n)
	}
}

func TestOverdueSignalRollbackAndConcurrency(t *testing.T) {
	f, _, issue, _ := conditionFixture(t)
	ctx := context.Background()
	f.Exec(t, `UPDATE issue SET status='in_progress', due_date='2000-01-01' WHERE id=$1`, issue)
	tx, err := f.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := recordOverdueRun(ctx, f.q.WithTx(tx), issue, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='overdue_run'`, issue); n != 0 {
		t.Fatalf("rollback left %d signals", n)
	}
	errs := make(chan error, 8)
	for i := 0; i < cap(errs); i++ {
		go func() {
			tx, err := f.Pool.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer tx.Rollback(ctx)
			if err = recordOverdueRun(ctx, f.q.WithTx(tx), issue, time.Now()); err == nil {
				err = tx.Commit(ctx)
			}
			errs <- err
		}()
	}
	for i := 0; i < cap(errs); i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='overdue_run'`, issue); n != 1 {
		t.Fatalf("concurrent signals = %d", n)
	}
}

func TestConcurrentOverdueWakeupsRecordOneSignal(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	ctx := context.Background()
	f.Exec(t, `UPDATE issue SET status='in_progress', due_date='2000-01-01' WHERE id=$1`, issue)
	a := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 1, Instruction: "First overdue wakeup"})
	b := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 1, Instruction: "Second overdue wakeup"})
	f.Exec(t, `UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id IN ($1,$2)`, a.ID, b.ID)
	a, err := f.q.LocklessWakeup(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err = f.q.LocklessWakeup(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	go func() { errs <- s.dispatch(ctx, a) }()
	go func() { errs <- s.dispatch(ctx, b) }()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := f.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1`, issue); n == 0 {
		t.Fatal("no wakeup run was queued")
	}
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='overdue_run'`, issue); n != 1 {
		t.Fatalf("concurrent wakeup signals = %d", n)
	}
}
