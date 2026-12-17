package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeIdleGuard struct {
	on                       bool
	onErr                    error
	legacyCalls, minuteCalls int
	sweepErr                 error
	next                     string
	cursors                  []string // the cursor each sweep was given
}

func (f *fakeIdleGuard) SweepIdleStarted(_ context.Context, legacy bool, cursor string) (string, error) {
	if legacy {
		f.legacyCalls++
	} else {
		f.minuteCalls++
	}
	f.cursors = append(f.cursors, cursor)
	return f.next, f.sweepErr
}
func (f *fakeIdleGuard) StepWatchdogOn(context.Context) (bool, error) { return f.on, f.onErr }

func at(h, m, s int) time.Time { return time.Date(2026, 12, 15, h, m, s, 0, time.UTC) }

func TestIdleStartedGuardPlans(t *testing.T) {
	cases := []struct {
		name string
		on   bool
		err  error
		now  time.Time
		want []time.Time
	}{
		{"off keeps the legacy slot only", false, nil, at(10, 7, 30), []time.Time{at(10, 5, 0)}},
		{"on adds the current minute first", true, nil, at(10, 7, 30), []time.Time{at(10, 7, 0), at(10, 5, 0)}},
		{"on at a five-minute boundary offers one slot", true, nil, at(10, 10, 12), []time.Time{at(10, 10, 0)}},
		{"settings read error offers the legacy slot only", true, errors.New("db down"), at(10, 7, 30), []time.Time{at(10, 5, 0)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guard := &fakeIdleGuard{on: tc.on, onErr: tc.err}
			got, err := idleStartedGuardPlans(guard)(context.Background(), ScopeGlobal, tc.now, LatestPlanInfo{})
			if err != nil {
				t.Fatalf("plans: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("plans = %v, want %v", got, tc.want)
			}
			for i := range got {
				if !got[i].Equal(tc.want[i]) {
					t.Fatalf("plans = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestIdleStartedGuardJobRoutesBySlot(t *testing.T) {
	guard := &fakeIdleGuard{}
	job := IdleStartedGuardJob(guard, &memCursors{})
	if err := job.validate(); err != nil {
		t.Fatalf("job spec invalid: %v", err)
	}
	if _, err := job.Handler(context.Background(), HandlerInput{PlanTime: at(10, 5, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := job.Handler(context.Background(), HandlerInput{PlanTime: at(10, 7, 0)}); err != nil {
		t.Fatal(err)
	}
	if guard.legacyCalls != 1 || guard.minuteCalls != 1 {
		t.Fatalf("legacy=%d minute=%d, want 1 and 1: a minute slot must not run the legacy sweep", guard.legacyCalls, guard.minuteCalls)
	}
}

// memCursors is an in-memory cursor store.
type memCursors struct {
	cursor    string
	loadErr   error
	saved     []string
	savedPlan []time.Time
}

func (m *memCursors) Load(context.Context, string) (string, error) { return m.cursor, m.loadErr }
func (m *memCursors) Save(_ context.Context, _ string, plan time.Time, cursor string) error {
	m.saved = append(m.saved, cursor)
	m.savedPlan = append(m.savedPlan, plan)
	return nil
}

func TestIdleStartedGuardJobCarriesCursorBetweenRuns(t *testing.T) {
	guard := &fakeIdleGuard{next: "next-cursor"}
	store := &memCursors{cursor: "stored"}
	job := IdleStartedGuardJob(guard, store)
	res, err := job.Handler(context.Background(), HandlerInput{PlanTime: at(10, 7, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if len(guard.cursors) != 1 || guard.cursors[0] != "stored" {
		t.Fatalf("sweep cursor = %v, want the stored cursor", guard.cursors)
	}
	if res.Result[idleStartedGuardCursorKey] != "next-cursor" {
		t.Fatalf("result = %v, want the next cursor recorded on the execution row", res.Result)
	}
}

// A failing sweep still records its cursor: a failed run writes no result, and
// one failing candidate must not pin the pass in place.
func TestIdleStartedGuardJobKeepsCursorWhenSweepFails(t *testing.T) {
	guard := &fakeIdleGuard{next: "past-the-bad-row", sweepErr: errors.New("one candidate failed")}
	store := &memCursors{}
	job := IdleStartedGuardJob(guard, store)
	if _, err := job.Handler(context.Background(), HandlerInput{PlanTime: at(10, 7, 0)}); err == nil {
		t.Fatal("the sweep error must still fail the run")
	}
	if len(store.saved) != 1 || store.saved[0] != "past-the-bad-row" || !store.savedPlan[0].Equal(at(10, 7, 0)) {
		t.Fatalf("saved = %v at %v, want the cursor on the failed plan", store.saved, store.savedPlan)
	}
}

func TestIdleStartedGuardJobStartsFromTheOldestWhenCursorReadFails(t *testing.T) {
	guard := &fakeIdleGuard{}
	job := IdleStartedGuardJob(guard, &memCursors{cursor: "ignored", loadErr: errors.New("db down")})
	if _, err := job.Handler(context.Background(), HandlerInput{PlanTime: at(10, 5, 0)}); err != nil {
		t.Fatal(err)
	}
	if guard.cursors[0] != "" {
		t.Fatalf("cursor = %q, want empty after a failed read", guard.cursors[0])
	}
}

// The real manager and PostgreSQL: the cursor a run returns is on its
// execution row, and the next run's sweep is given it.
func TestIdleStartedGuardCursorSurvivesThroughManagerAndPostgres(t *testing.T) {
	pool := integrationPool(t)
	name := uniqueJobName(t, "idle_guard_cursor")
	t.Cleanup(func() { cleanupExecutions(t, pool, name) })
	ctx := context.Background()
	store := NewIdleStartedGuardCursorStore(pool)

	now, err := dbNow(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	prev := FloorPlan(now, idleStartedGuardCadence).Add(-idleStartedGuardCadence)
	if _, err := pool.Exec(ctx, `
		INSERT INTO sys_cron_executions (job_name, scope_kind, scope_id, plan_time, status, attempt, max_attempts, result)
		VALUES ($1, 'global', 'global', $2, 'SUCCESS', 1, 1, jsonb_build_object($3::text, 'cursor-from-previous-run'))`,
		name, prev, idleStartedGuardCursorKey); err != nil {
		t.Fatalf("seed previous run: %v", err)
	}

	guard := &fakeIdleGuard{next: "cursor-after-this-run"}
	job := idleStartedGuardJobNamed(name, guard, store)
	job.ScheduleDelay = 0
	mgr := NewManager(pool, Options{RunnerID: "cursor-test"})
	if err := mgr.Register(job); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(guard.cursors) == 0 || guard.cursors[0] != "cursor-from-previous-run" {
		t.Fatalf("sweep cursors = %v, want the previous run's stored cursor", guard.cursors)
	}
	got, err := store.Load(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if got != "cursor-after-this-run" {
		t.Fatalf("stored cursor = %q, want the one this run returned", got)
	}
}

// A failed run writes no result of its own; Save puts the cursor on the
// running row and a failure keeps it.
func TestIdleStartedGuardCursorSaveSurvivesAFailedRun(t *testing.T) {
	pool := integrationPool(t)
	name := uniqueJobName(t, "idle_guard_cursor_fail")
	t.Cleanup(func() { cleanupExecutions(t, pool, name) })
	ctx := context.Background()
	store := NewIdleStartedGuardCursorStore(pool)
	plan := FloorPlan(time.Now(), idleStartedGuardMinute)
	if _, err := pool.Exec(ctx, `
		INSERT INTO sys_cron_executions (job_name, scope_kind, scope_id, plan_time, status, attempt, max_attempts)
		VALUES ($1, 'global', 'global', $2, 'RUNNING', 1, 1)`, name, plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, name, plan, "saved-before-failure"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sys_cron_executions SET status = 'FAILED' WHERE job_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load(ctx, name)
	if err != nil || got != "saved-before-failure" {
		t.Fatalf("Load = %q, %v, want the cursor saved before the failure", got, err)
	}
}
