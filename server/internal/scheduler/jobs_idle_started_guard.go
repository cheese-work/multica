package scheduler

import (
	"context"
	"log/slog"
	"time"
)

// IdleStartedGuard is the one candidate watchdog behind the job. The
// five-minute slot runs the legacy scan, settlement and notices plus any
// explicitly enabled step recovery; a minute slot runs step recovery alone.
type IdleStartedGuard interface {
	SweepIdleStartedIssues(context.Context) error
	SweepStepWatchdogMinute(context.Context) error
	// StepWatchdogOn reports whether a supported settings read found at least
	// one workspace with step_watchdog.mode explicitly on.
	StepWatchdogOn(context.Context) (bool, error)
}

const (
	idleStartedGuardCadence = 5 * time.Minute
	idleStartedGuardMinute  = time.Minute
)

// IdleStartedGuardJob runs the idle started-issue guard (CHE-2609). The legacy
// idle threshold is hours, so the five-minute slot bounds its detection error.
// Only an explicit step_watchdog.mode=on workspace adds the minute slot
// (CHE-11670): one scheduler, one durable lease table, no second clock.
func IdleStartedGuardJob(guard IdleStartedGuard) JobSpec {
	return JobSpec{
		Name:       "issue_idle_started_guard",
		RunTimeout: 2 * time.Minute, StaleTimeout: 3 * time.Minute, HeartbeatInterval: 20 * time.Second,
		AllowStaleReentry: true, MaxAttempts: 1, Scopes: StaticScopes(ScopeGlobal),
		MaxPlansPerTick: 2,
		PlansForScope:   idleStartedGuardPlans(guard),
		Handler: func(ctx context.Context, in HandlerInput) (HandlerResult, error) {
			if isIdleStartedGuardLegacySlot(in.PlanTime) {
				return HandlerResult{}, guard.SweepIdleStartedIssues(ctx)
			}
			return HandlerResult{}, guard.SweepStepWatchdogMinute(ctx)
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
