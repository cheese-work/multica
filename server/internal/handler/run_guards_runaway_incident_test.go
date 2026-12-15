package handler

import (
	"testing"
	"time"
)

// CHE-12636: the live incident. A workspace with the run budget, the weekly run
// guard and the stop-loss explicitly off enabled only run_guards.runaway=block,
// and every issue over the default weekly limit was refused with a card.
// This runs the real enqueue path, not just the mode readers.
const runawayIncidentSettings = `{"run_budget":{"mode":"off"},"run_guard":{"mode":"off","stop_loss":{"mode":"off"}},"run_guards":{"runaway":"block"}}`

func TestRunawayBlockWithExplicitOffAdmitsAnOverLimitIssue(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := weeklyCase(t, 12636001)
	// Over the weekly limit (30) and the stop-loss run limit (20), no PR.
	seedRuns(t, c, c.agentID, 35, 2*24*time.Hour)
	setAutoSettings(t, runawayIncidentSettings)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused although every sub-guard is explicitly off: %v", err)
	}
	var refusals, cards int
	dbfx.QueryRow(t, `SELECT count(*) FROM weekly_run_guard_refusal WHERE issue_id = $1`, c.issueID).Scan(&refusals)
	dbfx.QueryRow(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, c.issueID).Scan(&cards)
	if refusals != 0 || cards != 0 {
		t.Fatalf("refusals = %d, decision cards = %d, want none", refusals, cards)
	}
}

// The control: the same issue with the weekly guard not set to off is still
// refused, so the test above proves the explicit off and not a guard that never fires.
func TestRunawayBlockStillRefusesWhenWeeklyGuardIsNotOff(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := weeklyCase(t, 12636002)
	seedRuns(t, c, c.agentID, 30, 2*24*time.Hour)
	setAutoSettings(t, `{"run_budget":{"mode":"off"},"run_guard":{"stop_loss":{"mode":"off"}},"run_guards":{"runaway":"block"}}`)
	c.weeklyTripped(t)
}
