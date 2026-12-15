package handler

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-11670 step 5: one candidate watchdog, five-minute legacy slots, minute
// slots for explicitly on workspaces only, one owner per occurrence.

// legacyFinding reports the legacy finding for issueID from a fresh scan, and
// the settings that scan used.
func legacyFinding(t *testing.T, issueID string) (idleGuardFinding, bool) {
	t.Helper()
	findings, err := testHandler.checkIdleStartedIssues(context.Background())
	if err != nil {
		t.Logf("legacy scan returned (other workspaces may fail): %v", err)
	}
	for _, finding := range findings {
		if uuidToString(finding.IssueID) == issueID {
			return finding, true
		}
	}
	return idleGuardFinding{}, false
}

func step5IssueStatus(t *testing.T, issueID string) string {
	t.Helper()
	var status string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, issueID).Scan(&status)
	return status
}

func legacyGuardComments(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE 'Idle started-issue guard:%'`, issueID)
}

// Default upgrade parity: with step recovery absent, off or shadow the legacy
// scan finds the same idle agent occurrence it always did, acts on it, and
// recovery adds no row, task or comment.
func TestStep5_NotOnKeepsLegacyOwnership(t *testing.T) {
	for _, mode := range []string{"", "off", "shadow"} {
		t.Run("mode="+mode, func(t *testing.T) {
			f := setupStage2RecoveryFixture(t, true)
			if mode == "" {
				dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'step_watchdog' WHERE id = $1`, testWorkspaceID)
			} else {
				setWatchdogMode(t, mode)
			}
			idleGuardSetting(t, `{"mode":"act"}`)
			f.ageSignals(t, 5*time.Hour)

			finding, ok := legacyFinding(t, f.issueID)
			if !ok {
				t.Fatal("legacy scan lost an idle occurrence while step recovery is not on")
			}
			_ = testHandler.actOnIdleFinding(context.Background(), finding.settings, finding)
			if got := step5IssueStatus(t, f.issueID); got != "blocked" {
				t.Fatalf("status = %q, want the legacy move to blocked", got)
			}
			if n := len(f.recoverRows(t)); n != 0 {
				t.Fatalf("recover rows = %d, want 0 while step recovery is not on", n)
			}
		})
	}
}

// Concurrent five-minute and minute slots, from several servers, claim and
// dispatch one recovery for one occurrence.
func TestStep5_ConcurrentSlotsDispatchOnce(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	f.ageSignals(t, 15*time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_ = testHandler.SweepIdleStartedIssues(context.Background())
			} else {
				_ = testHandler.SweepStepWatchdogMinute(context.Background())
			}
		}(i)
	}
	wg.Wait()
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("recover rows = %d, want exactly 1", n)
	}
	if n := f.activeTasks(t); n != 1 {
		t.Fatalf("active tasks = %d, want exactly 1", n)
	}
}

// An on workspace's recovery owns an idle agent occurrence: the legacy scan
// does not list it and a forced legacy action leaves it alone.
func TestStep5_OnOwnedOccurrenceIsNotMovedByLegacy(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	idleGuardSetting(t, `{"mode":"act"}`)
	f.ageSignals(t, 5*time.Hour)

	if _, ok := legacyFinding(t, f.issueID); ok {
		t.Fatal("legacy scan listed an occurrence that on-mode recovery owns")
	}
	// A stale finding from before the mode flipped must not move it either.
	stale := idleGuardFinding{WorkspaceID: parseUUID(testWorkspaceID), IssueID: parseUUID(f.issueID), Status: "in_progress", IdleSince: time.Now().Add(-5 * time.Hour)}
	stale.settings.Guard.Mode = "act"
	_ = testHandler.actOnIdleFinding(context.Background(), stale.settings, stale)
	if got := step5IssueStatus(t, f.issueID); got != "in_progress" {
		t.Fatalf("status = %q: legacy moved an on-owned occurrence", got)
	}
	if n := legacyGuardComments(t, f.issueID); n != 0 {
		t.Fatalf("legacy comments = %d, want 0", n)
	}
}

// CHE-11662: an on workspace, a member-filtered wake and idle past the legacy
// hours give exactly one visible hold and zero recovery task.
func TestStep5_OnHumanWaitPastLegacyHoursGetsOneVisibleHold(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	idleGuardSetting(t, `{"mode":"act"}`)
	f.ageSignals(t, 5*time.Hour)
	dbfx.Insert(t, "issue_wakeup", testutil.Cols{"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": f.issueID, "agent_id": f.authorID,
		"created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "continuous",
		"event_types": testutil.Raw(`ARRAY['comment.created']`), "filter_actor_type": "member", "filter_actor_id": testUserID})

	finding, ok := legacyFinding(t, f.issueID)
	if !ok {
		t.Fatal("a genuine human wait past the legacy hours was not surfaced for its visible hold")
	}
	for i := 0; i < 3; i++ {
		_ = testHandler.actOnIdleFinding(context.Background(), finding.settings, finding)
		sweepMinute(t)
	}
	if got := step5IssueStatus(t, f.issueID); got != "blocked" {
		t.Fatalf("status = %q, want the visible blocked hold", got)
	}
	if n := legacyGuardComments(t, f.issueID); n != 1 {
		t.Fatalf("visible hold comments = %d, want exactly 1", n)
	}
	if n := len(f.recoverRows(t)); n != 0 {
		t.Fatalf("recover rows = %d, want 0: a wait is never dispatch permission", n)
	}
	// The legacy hold's own owner alert ("Idle started issue moved") is the
	// owner-bearing half of the visible hold: exactly one. Any other live task
	// would be a recovery dispatch.
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched','running') AND COALESCE(trigger_summary, '') = 'Idle started issue moved'`, f.issueID); n != 1 {
		t.Fatalf("hold owner alerts = %d, want exactly 1", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched','running') AND COALESCE(trigger_summary, '') <> 'Idle started issue moved'`, f.issueID); n != 0 {
		t.Fatalf("recovery tasks = %d, want 0", n)
	}
}

// The same wait under the legacy hours stays untouched.
func TestStep5_OnHumanWaitUnderLegacyHoursIsUntouched(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	idleGuardSetting(t, `{"mode":"act"}`)
	f.ageSignals(t, time.Hour)
	dbfx.Insert(t, "issue_wakeup", testutil.Cols{"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": f.issueID, "agent_id": f.authorID,
		"created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "continuous",
		"event_types": testutil.Raw(`ARRAY['comment.created']`), "filter_actor_type": "member", "filter_actor_id": testUserID})
	_ = testHandler.SweepStepWatchdogMinute(context.Background())
	_ = testHandler.SweepIdleStartedIssues(context.Background())
	if got := step5IssueStatus(t, f.issueID); got != "in_progress" {
		t.Fatalf("status = %q, want untouched", got)
	}
	if n := len(f.recoverRows(t)) + legacyGuardComments(t, f.issueID); n != 0 {
		t.Fatalf("rows+comments = %d, want 0", n)
	}
}

// A minute slot never runs the legacy scan, action or settlement; the
// five-minute slot does. Cadence is therefore independent of other workspaces
// being on.
func TestStep5_MinuteSlotDoesNotRunLegacyWork(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	setWatchdogMode(t, "off")
	idleGuardSetting(t, `{"mode":"act"}`)
	f.ageSignals(t, 5*time.Hour)

	_ = testHandler.SweepStepWatchdogMinute(context.Background())
	if got := step5IssueStatus(t, f.issueID); got != "in_progress" {
		t.Fatalf("minute slot moved the issue to %q: legacy work must stay on the five-minute grid", got)
	}
	_ = testHandler.SweepIdleStartedIssues(context.Background())
	if got := step5IssueStatus(t, f.issueID); got != "blocked" {
		t.Fatalf("five-minute slot left the issue at %q, want the legacy move", got)
	}
}

func sweepMinute(t *testing.T) {
	t.Helper()
	if err := testHandler.SweepStepWatchdogMinute(context.Background()); err != nil {
		t.Logf("minute sweep returned (other workspaces may fail): %v", err)
	}
}

// Off, shadow and absent never make the scheduler offer minute slots.
func TestStep5_StepWatchdogOnFollowsSettings(t *testing.T) {
	setWatchdogMode(t, "off")
	if on, err := testHandler.StepWatchdogOn(context.Background()); err != nil {
		t.Fatal(err)
	} else if on {
		// Another workspace in a shared test database may be on; assert ours.
		var mine bool
		dbfx.QueryRow(t, `SELECT settings -> 'step_watchdog' ->> 'mode' = 'on' FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&mine)
		if mine {
			t.Fatal("StepWatchdogOn true with mode off")
		}
	}
	setWatchdogMode(t, "on")
	if on, err := testHandler.StepWatchdogOn(context.Background()); err != nil || !on {
		t.Fatalf("StepWatchdogOn = %v, %v with mode on, want true", on, err)
	}
}

func TestStep5_BoundedFindingsAreOldestFirstWithRotatingWindow(t *testing.T) {
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	var all []correctedStepWatchdogFinding
	for i := 0; i < 100; i++ {
		all = append(all, correctedStepWatchdogFinding{IssueID: parseUUID(uuid.NewString()), IdleSince: base.Add(time.Duration(i) * time.Minute)})
	}
	first := boundStepWatchdogFindings(append([]correctedStepWatchdogFinding(nil), all...), base)
	if len(first) != stepWatchdogSweepBatch {
		t.Fatalf("batch = %d, want %d", len(first), stepWatchdogSweepBatch)
	}
	for i := 0; i < stepWatchdogSweepOldest; i++ {
		if !first[i].IdleSince.Equal(all[i].IdleSince) {
			t.Fatalf("slot %d is not the %dth oldest", i, i)
		}
	}
	seen := map[string]bool{}
	for minute := 0; minute < 100; minute++ {
		for _, finding := range boundStepWatchdogFindings(append([]correctedStepWatchdogFinding(nil), all...), base.Add(time.Duration(minute)*time.Minute)) {
			seen[uuidToString(finding.IssueID)] = true
		}
	}
	if len(seen) != len(all) {
		t.Fatalf("rotation covered %d of %d candidates; a saturated set starves its tail", len(seen), len(all))
	}
}
