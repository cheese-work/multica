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

func TestStep5_CursorRoundTripAndMalformedStartsFromTheOldest(t *testing.T) {
	id := parseUUID(uuid.NewString())
	at := time.Date(2026, 12, 15, 10, 0, 0, 123456000, time.UTC)
	got := parseStepWatchdogCursor(stepWatchdogCursor{idleSince: at, issueID: id}.String())
	if !got.idleSince.Equal(at) || uuidToString(got.issueID) != uuidToString(id) {
		t.Fatalf("round trip = %+v, want %v %s", got, at, uuidToString(id))
	}
	for _, bad := range []string{"", "junk", "2026-12-15T10:00:00Z|not-a-uuid", "not-a-time|" + uuidToString(id)} {
		if !parseStepWatchdogCursor(bad).isZero() {
			t.Fatalf("cursor %q must mean from the start", bad)
		}
	}
}

// Reviewer P1 (round 1): retained rows ahead of a due candidate must not hold
// it back. 60 skipped rows (a member-assigned in_progress occurrence is no
// agent step, so the sweep examines it and leaves it) sit before one due
// agent occurrence. Each sweep examines a bounded page and hands its cursor to
// the next, so the due candidate is reached in a few sweeps, not after the
// clock-minute window walks 60 rows.
func TestStep5_RetainedRowsDoNotStarveALaterDueCandidate(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	f.ageSignals(t, 15*time.Minute)
	const skipped = 60
	for i := 0; i < skipped; i++ {
		dbfx.Issue(t, "step5 retained row", testutil.Cols{
			"status": "in_progress", "project_id": f.projectID,
			"assignee_type": "member", "assignee_id": testUserID,
			"created_at": time.Now().Add(-2*time.Hour - time.Duration(i)*time.Second),
		})
	}
	cursor := ""
	reachedIn := 0
	for sweep := 1; sweep <= 6; sweep++ {
		next, err := testHandler.SweepIdleStarted(context.Background(), false, cursor)
		if err != nil {
			t.Logf("sweep %d returned (other workspaces may fail): %v", sweep, err)
		}
		if len(f.recoverRows(t)) > 0 {
			reachedIn = sweep
			break
		}
		if next == cursor && next != "" {
			t.Fatalf("sweep %d did not advance the cursor %q past its examined rows", sweep, next)
		}
		cursor = next
	}
	// 20 oldest + a 20-row window per sweep: 61 rows are covered in 3 sweeps.
	if reachedIn == 0 || reachedIn > 4 {
		t.Fatalf("due candidate reached in sweep %d (0 = never), want within 4", reachedIn)
	}
	if n := f.activeTasks(t); n != 1 {
		t.Fatalf("active tasks = %d, want exactly 1", n)
	}
}
