package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// IdleStartedGuard is the one candidate watchdog behind the job. The
// five-minute slot runs the legacy scan, settlement and notices plus any
// explicitly enabled step recovery; a minute slot runs step recovery alone.
type IdleStartedGuard interface {
	// SweepIdleStarted runs one slot. cursor is the step-recovery keyset cursor
	// the previous sweep returned (empty = from the start); the result is the
	// cursor to keep, set even when the sweep also reports an error.
	SweepIdleStarted(ctx context.Context, legacySlot bool, cursor string) (string, error)
	// StepWatchdogOn reports whether a supported settings read found at least
	// one workspace with step_watchdog.mode explicitly on.
	StepWatchdogOn(context.Context) (bool, error)
}

// IdleStartedGuardCursorStore keeps the step-recovery cursor in the
// scheduler's own execution rows (sys_cron_executions.result), so it survives
// restart and works across servers with no second table or clock.
type IdleStartedGuardCursorStore interface {
	// Load returns the newest stored cursor of the job, or "" when none.
	Load(ctx context.Context, job string) (string, error)
	// Save records cursor on the running execution of (job, planTime). It is
	// the only way a cursor survives a failed run, which writes no result.
	Save(ctx context.Context, job string, planTime time.Time, cursor string) error
}

const (
	jobNameIdleStartedGuard   = "issue_idle_started_guard"
	idleStartedGuardCursorKey = "step_cursor"
)

const (
	idleStartedGuardCadence = 5 * time.Minute
	idleStartedGuardMinute  = time.Minute
)

// IdleStartedGuardJob runs the idle started-issue guard (CHE-2609). The legacy
// idle threshold is hours, so the five-minute slot bounds its detection error.
// Only an explicit step_watchdog.mode=on workspace adds the minute slot
// (CHE-11670): one scheduler, one durable lease table, no second clock.
func IdleStartedGuardJob(guard IdleStartedGuard, cursors IdleStartedGuardCursorStore) JobSpec {
	return idleStartedGuardJobNamed(jobNameIdleStartedGuard, guard, cursors)
}

// idleStartedGuardJobNamed lets tests run the real spec under an isolated name.
func idleStartedGuardJobNamed(name string, guard IdleStartedGuard, cursors IdleStartedGuardCursorStore) JobSpec {
	return JobSpec{
		Name:       name,
		RunTimeout: 2 * time.Minute, StaleTimeout: 3 * time.Minute, HeartbeatInterval: 20 * time.Second,
		AllowStaleReentry: true, MaxAttempts: 1, Scopes: StaticScopes(ScopeGlobal),
		MaxPlansPerTick: 2,
		PlansForScope:   idleStartedGuardPlans(guard),
		Handler: func(ctx context.Context, in HandlerInput) (HandlerResult, error) {
			cursor, err := cursors.Load(ctx, name)
			if err != nil {
				// A lost cursor only restarts the pass at the oldest row.
				slog.Warn("scheduler: step watchdog cursor read failed; starting from the oldest row", "error", err)
				cursor = ""
			}
			next, sweepErr := guard.SweepIdleStarted(ctx, isIdleStartedGuardLegacySlot(in.PlanTime), cursor)
			if sweepErr != nil {
				// A failed run records no result: keep the cursor so one failing
				// row cannot pin the pass in place.
				if saveErr := cursors.Save(context.WithoutCancel(ctx), name, in.PlanTime, next); saveErr != nil {
					slog.Warn("scheduler: step watchdog cursor save failed", "error", saveErr)
				}
				return HandlerResult{}, sweepErr
			}
			return HandlerResult{Result: map[string]any{idleStartedGuardCursorKey: next}}, nil
		},
	}
}

func isIdleStartedGuardLegacySlot(planTime time.Time) bool {
	planTime = planTime.UTC()
	return planTime.Equal(planTime.Truncate(idleStartedGuardCadence))
}

// idleStartedGuardPlans always offers the latest five-minute slot, which keeps
// the legacy cadence and its latest-only catch-up. When a supported settings
// read shows a workspace on, it also offers the current minute slot, first, so
// a caught-up legacy scan cannot starve recovery that is due. A read error
// offers the legacy slot only. The unique (job, scope, plan_time) lease makes
// repeated offers harmless.
func idleStartedGuardPlans(guard IdleStartedGuard) func(context.Context, Scope, time.Time, LatestPlanInfo) ([]time.Time, error) {
	return func(ctx context.Context, _ Scope, now time.Time, _ LatestPlanInfo) ([]time.Time, error) {
		legacy := FloorPlan(now, idleStartedGuardCadence)
		on, err := guard.StepWatchdogOn(ctx)
		if err != nil {
			slog.Warn("scheduler: step watchdog settings read failed; minute slot skipped", "error", err)
			return []time.Time{legacy}, nil
		}
		minute := FloorPlan(now, idleStartedGuardMinute)
		if !on || minute.Equal(legacy) {
			return []time.Time{legacy}, nil
		}
		return []time.Time{minute, legacy}, nil
	}
}

// NewIdleStartedGuardCursorStore stores the cursor in sys_cron_executions.
func NewIdleStartedGuardCursorStore(pool *pgxpool.Pool) IdleStartedGuardCursorStore {
	return cronCursorStore{pool: pool}
}

type cronCursorStore struct{ pool *pgxpool.Pool }

func (s cronCursorStore) Load(ctx context.Context, job string) (string, error) {
	var cursor string
	err := s.pool.QueryRow(ctx, `
		SELECT result ->> $2
		  FROM sys_cron_executions
		 WHERE job_name = $1
		   AND result ->> $2 IS NOT NULL
		 ORDER BY plan_time DESC
		 LIMIT 1
	`, job, idleStartedGuardCursorKey).Scan(&cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return cursor, err
}

func (s cronCursorStore) Save(ctx context.Context, job string, planTime time.Time, cursor string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE sys_cron_executions
		   SET result = jsonb_set(COALESCE(result, '{}'::jsonb), ARRAY[$3::text], to_jsonb($4::text))
		 WHERE job_name = $1
		   AND plan_time = $2
		   AND status = 'RUNNING'
	`, job, planTime.UTC(), idleStartedGuardCursorKey, cursor)
	return err
}
