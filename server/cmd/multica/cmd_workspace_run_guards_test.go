package main

import (
	"strings"
	"testing"
)

// CHE-12636: `workspace get` must show what the server enforces.
func TestEffectiveRunGuardsSummary(t *testing.T) {
	ws := map[string]any{"effective_run_guards": map[string]any{
		"runaway_mode": "block", "run_budget_mode": "off",
		"weekly_run_guard_mode": "off", "weekly_max_runs": float64(30),
		"stop_loss_mode": "off", "stop_loss_runs": float64(20), "stop_loss_tokens": float64(5000000),
	}}
	got := effectiveRunGuardsSummary(ws)
	for _, want := range []string{"runaway=block", "run_budget=off", "weekly=off(max 30 runs)", "stop_loss=off(20 runs, 5000000 tokens)"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary %q lacks %q", got, want)
		}
	}
	if effectiveRunGuardsSummary(map[string]any{}) != "" {
		t.Error("an older server without the field must render empty")
	}
}
