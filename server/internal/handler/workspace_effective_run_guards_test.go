package handler

import "testing"

// CHE-12636: the response must show what the server enforces, so an explicit
// off sub-setting never reads as off while a budget is enforced, or the reverse.
func TestEffectiveRunGuardsFollowsPrecedence(t *testing.T) {
	got := effectiveRunGuards([]byte(`{"run_budget":{"mode":"off"},"run_guard":{"mode":"off","stop_loss":{"mode":"off"}},"run_guards":{"runaway":"block"}}`))
	if got.RunBudgetMode != "off" || got.WeeklyRunGuardMode != "off" || got.StopLossMode != "off" {
		t.Fatalf("explicit off must stay off under runaway=block, got %+v", got)
	}
	if got.RunawayMode != "block" {
		t.Fatalf("runaway mode must be reported, got %+v", got)
	}
	// The environment decides the weekly limit; pin it so the test is hermetic.
	t.Setenv("MULTICA_WEEKLY_RUN_GUARD_MAX_RUNS", "30")
	got = effectiveRunGuards([]byte(`{"run_guards":{"runaway":"block"}}`))
	if got.RunBudgetMode != "block" || got.WeeklyRunGuardMode != "block" || got.StopLossMode != "warn" {
		t.Fatalf("runaway=block must not raise unset sub-settings, got %+v", got)
	}
	if got.StopLossRuns <= 0 || got.StopLossTokens <= 0 || got.WeeklyMaxRuns != 30 {
		t.Fatalf("thresholds must be reported, got %+v", got)
	}
	// A zero weekly limit disables the guard; the display must not say block.
	t.Setenv("MULTICA_WEEKLY_RUN_GUARD_MAX_RUNS", "0")
	got = effectiveRunGuards([]byte(`{"run_guards":{"runaway":"block"}}`))
	if got.WeeklyRunGuardMode != "off" || got.WeeklyMaxRuns != 0 {
		t.Fatalf("a zero weekly limit must report off, got %+v", got)
	}
}
