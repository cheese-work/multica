package handler

import "testing"

// CHE-12636: the response must show what the server enforces, so an explicit
// off sub-setting never reads as off while a budget is enforced, or the reverse.
func TestEffectiveRunGuardsFollowsPrecedence(t *testing.T) {
	got := effectiveRunGuards([]byte(`{"run_budget":{"mode":"off"},"run_guard":{"mode":"off","stop_loss":{"mode":"off"}},"run_guards":{"runaway":"block"}}`))
	if got.RunBudgetMode != "off" || got.WeeklyRunGuardMode != "off" || got.StopLossMode != "off" {
		t.Fatalf("explicit off must stay off under runaway=block, got %+v", got)
	}
	got = effectiveRunGuards([]byte(`{"run_guards":{"runaway":"block"}}`))
	if got.RunBudgetMode != "block" || got.WeeklyRunGuardMode != "block" || got.StopLossMode != "block" {
		t.Fatalf("unset sub-settings follow runaway=block, got %+v", got)
	}
	if got.StopLossRuns <= 0 || got.StopLossTokens <= 0 || got.WeeklyMaxRuns == 0 {
		t.Fatalf("thresholds must be reported, got %+v", got)
	}
}
