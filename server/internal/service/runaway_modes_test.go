package service

import "testing"

func TestRunawayGroupedModeOverridesLegacyReaders(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		weekly   string
		stopLoss string
		budget   string
	}{
		{
			name:     "off overrides every legacy mode",
			settings: `{"run_guard":{"mode":"block","stop_loss":{"mode":"warn"}},"run_budget":{"mode":"block"},"run_guards":{"runaway":"off"}}`,
			weekly:   WeeklyRunGuardOff,
			stopLoss: WeeklyRunGuardOff,
			budget:   RunBudgetModeOff,
		},
		{
			name:     "warn overrides legacy warn and block but not explicit off",
			settings: `{"run_guard":{"mode":"off","stop_loss":{"mode":"block"}},"run_budget":{"mode":"warn"},"run_guards":{"runaway":"warn"}}`,
			weekly:   WeeklyRunGuardOff,
			stopLoss: WeeklyRunGuardWarn,
			budget:   RunBudgetModeWarn,
		},
		{
			name:     "block never raises explicit warn or off",
			settings: `{"run_guard":{"mode":"warn","stop_loss":{"mode":"off"}},"run_budget":{"mode":"off"},"run_guards":{"runaway":"block"}}`,
			weekly:   WeeklyRunGuardWarn,
			stopLoss: WeeklyRunGuardOff,
			budget:   RunBudgetModeOff,
		},
		{
			// CHE-12636: the live incident. Enabling only the umbrella must not
			// switch on the weekly budget or the stop-loss the operator turned off.
			name:     "runaway block keeps explicit off sub-settings off",
			settings: `{"run_budget":{"mode":"off"},"run_guard":{"mode":"off","stop_loss":{"mode":"off"}},"run_guards":{"runaway":"block"}}`,
			weekly:   WeeklyRunGuardOff,
			stopLoss: WeeklyRunGuardOff,
			budget:   RunBudgetModeOff,
		},
		{
			// Unset sub-settings keep their own defaults: the umbrella must not
			// raise the stop-loss from its warn default to block.
			name:     "runaway block does not raise unset sub-settings",
			settings: `{"run_guards":{"runaway":"block"}}`,
			weekly:   WeeklyRunGuardBlock,
			stopLoss: WeeklyRunGuardWarn,
			budget:   RunBudgetModeBlock,
		},
		{
			name:     "absent keeps defaults",
			settings: `{}`,
			weekly:   WeeklyRunGuardBlock,
			stopLoss: WeeklyRunGuardWarn,
			budget:   RunBudgetModeBlock,
		},
		{
			name:     "absent keeps each legacy mode",
			settings: `{"run_guard":{"mode":"warn","stop_loss":{"mode":"off"}},"run_budget":{"mode":"warn"}}`,
			weekly:   WeeklyRunGuardWarn,
			stopLoss: WeeklyRunGuardOff,
			budget:   RunBudgetModeWarn,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := []byte(tc.settings)
			if got := WeeklyRunGuardModeFromSettings(settings); got != tc.weekly {
				t.Fatalf("weekly mode = %q, want %q", got, tc.weekly)
			}
			if got := StopLossModeFromSettings(settings); got != tc.stopLoss {
				t.Fatalf("stop-loss mode = %q, want %q", got, tc.stopLoss)
			}
			if got := RunBudgetModeFromSettings(settings); got != tc.budget {
				t.Fatalf("run-budget mode = %q, want %q", got, tc.budget)
			}
		})
	}
}
