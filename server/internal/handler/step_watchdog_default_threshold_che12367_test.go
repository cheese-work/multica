package handler

import (
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12367: with step_watchdog.mode=on and no after_minutes, the silent-step
// threshold is 30 minutes (was 24 h). The fixture pins after_minutes to 5, so
// these tests clear it and run on the real default.

func TestStepWatchdogDefaultThresholdIs30Minutes(t *testing.T) {
	if stepWatchdogDefaultMinutes != 30 {
		t.Fatalf("stepWatchdogDefaultMinutes = %d, want 30", stepWatchdogDefaultMinutes)
	}
	p := stepWatchdogPolicyFromSettings([]byte(`{"step_watchdog":{"mode":"on"}}`))
	if p.AfterMinutes != 30 || p.Threshold() != 30*time.Minute || !p.CanMutate() {
		t.Fatalf("policy = %+v, want mode on, 30 minutes", p)
	}
	// An explicit value still wins; an invalid one falls back to 30.
	if p := stepWatchdogPolicyFromSettings([]byte(`{"step_watchdog":{"mode":"on","after_minutes":120}}`)); p.AfterMinutes != 120 {
		t.Fatalf("explicit after_minutes = %d, want 120", p.AfterMinutes)
	}
	if p := stepWatchdogPolicyFromSettings([]byte(`{"step_watchdog":{"mode":"on","after_minutes":4}}`)); p.AfterMinutes != 30 {
		t.Fatalf("invalid after_minutes = %d, want fallback 30", p.AfterMinutes)
	}
	// The mode default is unchanged: no setting means shadow, which never mutates.
	if p := stepWatchdogPolicyFromSettings([]byte(`{}`)); p.Mode != stepWatchdogShadow || p.CanMutate() {
		t.Fatalf("absent setting = %+v, want shadow without mutation", p)
	}
}

// useDefaultWatchdogThreshold removes the fixture's 5-minute override.
func useDefaultWatchdogThreshold(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `UPDATE workspace SET settings = settings #- '{step_watchdog,after_minutes}' WHERE id = $1`, testWorkspaceID)
}

func TestStepWatchdogDefaultThreshold_RedispatchesOnceAfter30Minutes(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	useDefaultWatchdogThreshold(t)

	f.ageSignals(t, 20*time.Minute)
	sweep(t)
	if n := len(f.recoverRows(t)); n != 0 || f.activeTasks(t) != 0 {
		t.Fatalf("20 minutes silent: recover rows = %d, active tasks = %d, want 0 and 0", n, f.activeTasks(t))
	}

	f.ageSignals(t, 45*time.Minute)
	sweep(t)
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("45 minutes silent: recover rows = %d, want 1", n)
	}
	if n := f.activeTasksFor(t, f.authorID); n != 1 {
		t.Fatalf("45 minutes silent: author tasks = %d, want 1 re-dispatch", n)
	}

	// Duplicate: the same step entry gets no second re-dispatch, even once the
	// recovery run is gone and the step is silent again.
	f.settleTasks(t)
	for i := 0; i < 3; i++ {
		f.ageSignals(t, 45*time.Minute)
		sweep(t)
	}
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("after repeat sweeps: recover rows = %d, want 1", n)
	}
	if n := f.activeTasks(t); n != 0 {
		t.Fatalf("after repeat sweeps: active tasks = %d, want 0 new tasks", n)
	}
}

func TestStepWatchdogDefaultThreshold_IneligibleStepsAreLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f stage2RecoveryFixture)
	}{
		{"queued run", func(t *testing.T, f stage2RecoveryFixture) {
			dbfx.Task(t, f.authorID, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "queued"})
		}},
		{"running run", func(t *testing.T, f stage2RecoveryFixture) {
			dbfx.Task(t, f.authorID, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "running", "started_at": testutil.Raw("now()")})
		}},
		{"enabled wakeup", func(t *testing.T, f stage2RecoveryFixture) {
			dbfx.Insert(t, "issue_wakeup", testutil.Cols{
				"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": f.issueID,
				"agent_id": f.authorID, "created_by": testUserID, "instruction": "later",
				"kind": "at", "mode": "once", "next_fire_at": testutil.Raw("now() + interval '1 hour'"),
			})
		}},
		{"non-agent step", func(t *testing.T, f stage2RecoveryFixture) {
			wf := createTestWorkflowSteps(t, "S2-Human-"+workflowTestSuffix(), []map[string]any{
				{"status_key": "backlog"},
				{"status_key": "todo"},
				{"status_key": "in_progress", "handler": map[string]any{"type": "human_in_charge"}},
				{"status_key": "done"},
			})
			setProjectWorkflow(t, f.projectID, map[string]any{"workflow_id": wf.ID})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupStage2RecoveryFixture(t, true)
			useDefaultWatchdogThreshold(t)
			tc.setup(t, f)
			before := taskCount(t, f.issueID)
			// ageSignals also ages the task rows, so the queued or running run stays
			// the only reason the step is not eligible.
			f.ageSignals(t, 45*time.Minute)
			sweep(t)
			if n := len(f.recoverRows(t)); n != 0 {
				t.Fatalf("recover rows = %d, want 0", n)
			}
			if n := taskCount(t, f.issueID); n != before {
				t.Fatalf("task rows = %d, want %d (no re-dispatch)", n, before)
			}
		})
	}
}

// A step that cannot be re-dispatched is routed with a named reason, not left
// silent and not retried.
func TestStepWatchdogDefaultThreshold_FallbackCarriesNamedReason(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	useDefaultWatchdogThreshold(t)
	dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, f.authorID)
	f.ageSignals(t, 45*time.Minute)
	sweep(t)

	rows := f.recoverRows(t)
	if len(rows) != 1 {
		t.Fatalf("recover rows = %d, want 1 held row", len(rows))
	}
	if rows[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("outcome = %q, want %q", rows[0].Outcome, recoveryOutcomeHeld)
	}
	const wantReason = "recovery-admission-refused:agent is archived"
	if reason := decodeRecoveryDetails(t, rows[0].Details).Reason; reason != wantReason {
		t.Fatalf("hold reason = %q, want %q", reason, wantReason)
	}
	// The reason is visible on the issue: the terminal comment names it and the
	// step is routed to its blocked status.
	var holdComments int
	dbfx.QueryRow(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE '%reason=' || $2 || '%'`, f.issueID, wantReason).Scan(&holdComments)
	if holdComments != 1 {
		t.Fatalf("system comments naming %q = %d, want 1", wantReason, holdComments)
	}
	if status := f.reload(t).Status; status != "blocked" {
		t.Fatalf("status after hold = %q, want blocked", status)
	}
	if n := f.activeTasksFor(t, f.authorID); n != 0 {
		t.Fatalf("archived author tasks = %d, want 0", n)
	}
	total := taskCount(t, f.issueID)
	for i := 0; i < 3; i++ {
		f.ageSignals(t, 45*time.Minute)
		sweep(t)
	}
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("recover rows after repeat sweeps = %d, want 1", n)
	}
	if n := taskCount(t, f.issueID); n != total {
		t.Fatalf("task rows after repeat sweeps = %d, want %d", n, total)
	}
}
