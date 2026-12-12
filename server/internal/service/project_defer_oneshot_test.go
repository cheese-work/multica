package service

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func setProjectStatus(t *testing.T, f principalFixture, s *IssueWakeupService, projectID, status string) {
	t.Helper()
	_, err := s.Tasks.UpdateProject(context.Background(), util.MustParseUUID(f.WorkspaceID), db.UpdateProjectParams{
		ID: util.MustParseUUID(projectID), Status: pgtype.Text{String: status, Valid: true},
	}, false, nil)
	if err != nil {
		t.Fatalf("flip project to %s: %v", status, err)
	}
}

func lockedRule(t *testing.T, f principalFixture, id pgtype.UUID) db.IssueWakeup {
	t.Helper()
	w, err := f.q.LocklessWakeup(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// CHE-12648 (slice A of CHE-12592): a one-shot that came due while its project
// was paused is deferred, not killed. It keeps its due time through the pause
// and fires once after the resume. every/cron rules still skip missed slots.
func TestPausedProjectDefersDueOneShot(test *testing.T) {
	fixture, wakeups, issue, agent := conditionFixture(test)
	projectID := fixture.Project(test, "Deferred one-shot", testutil.Cols{"status": "in_progress"})
	fixture.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issue, projectID)
	oneShot := wakeCreate(test, fixture, wakeups, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 60, Instruction: "Fire once after the pause"})
	every := wakeCreate(test, fixture, wakeups, issue, WakeupInput{AgentID: agent, Kind: "every", IntervalSeconds: 600, Instruction: "Skip missed slots"})
	cron := wakeCreate(test, fixture, wakeups, issue, WakeupInput{AgentID: agent, Kind: "cron", CronExpression: "* * * * *", Timezone: "Asia/Bangkok", Instruction: "Skip missed cron slots"})
	// All three came due during the pause window.
	fixture.Exec(test, "UPDATE issue_wakeup SET next_fire_at=now()-interval '2 hours' WHERE id=ANY($1::uuid[])", []pgtype.UUID{oneShot.ID, every.ID, cron.ID})
	due := lockedRule(test, fixture, oneShot.ID).NextFireAt

	setProjectStatus(test, fixture, wakeups, projectID, "paused")
	paused := lockedRule(test, fixture, oneShot.ID)
	if !paused.Enabled {
		test.Error("due one-shot was disabled by the pause")
	}
	if !paused.NextFireAt.Valid || !paused.NextFireAt.Time.Equal(due.Time) {
		test.Errorf("pause moved next_fire_at: %v, want %v", paused.NextFireAt, due)
	}
	if paused.LastError.String == "project_inactive" {
		test.Error("deferred one-shot carries last_error=project_inactive")
	}
	tickWorkspace(test, fixture, wakeups)
	if count := wakeRuns(test, fixture, oneShot.ID); count != 0 {
		test.Errorf("one-shot fired %d runs while paused", count)
	}
	for _, rule := range []db.IssueWakeup{every, cron} {
		got := lockedRule(test, fixture, rule.ID)
		if !got.NextFireAt.Valid || !got.NextFireAt.Time.After(time.Now()) {
			test.Errorf("%s rule did not skip its missed slots: next_fire_at=%v", rule.Kind, got.NextFireAt)
		}
	}

	setProjectStatus(test, fixture, wakeups, projectID, "in_progress")
	resumed := lockedRule(test, fixture, oneShot.ID)
	if !resumed.Enabled || !resumed.NextFireAt.Valid {
		test.Fatalf("resume lost the one-shot: enabled=%v next_fire_at=%v", resumed.Enabled, resumed.NextFireAt)
	}
	if resumed.LastError.Valid {
		test.Errorf("resumed one-shot retains error %q", resumed.LastError.String)
	}
	tickWorkspace(test, fixture, wakeups)
	if count := wakeRuns(test, fixture, oneShot.ID); count != 1 {
		test.Fatalf("first tick after resume started %d one-shot runs, want 1", count)
	}
	tickWorkspace(test, fixture, wakeups)
	if count := wakeRuns(test, fixture, oneShot.ID); count != 1 {
		test.Errorf("one-shot fired %d times, want exactly once", count)
	}
	for _, rule := range []db.IssueWakeup{every, cron} {
		if count := wakeRuns(test, fixture, rule.ID); count != 0 {
			test.Errorf("%s rule replayed %d missed slots after resume", rule.Kind, count)
		}
	}
}

// A project with many overdue one-shots does not release them all at once:
// the resume spreads them in batches (CHE-9000: a 5,365-issue project).
func TestResumeStaggersOverdueOneShots(test *testing.T) {
	oldBatch, oldStep := projectResumeStaggerBatch, projectResumeStaggerStep
	projectResumeStaggerBatch, projectResumeStaggerStep = 2, 10*time.Second
	test.Cleanup(func() { projectResumeStaggerBatch, projectResumeStaggerStep = oldBatch, oldStep })
	fixture, wakeups, issue, agent := conditionFixture(test)
	projectID := fixture.Project(test, "Staggered one-shots", testutil.Cols{"status": "in_progress"})
	fixture.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issue, projectID)
	var ids []pgtype.UUID
	for range 5 {
		rule := wakeCreate(test, fixture, wakeups, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 60, Instruction: "Staggered"})
		ids = append(ids, rule.ID)
	}
	fixture.Exec(test, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 hour' WHERE id=ANY($1::uuid[])", ids)
	setProjectStatus(test, fixture, wakeups, projectID, "paused")
	setProjectStatus(test, fixture, wakeups, projectID, "in_progress")
	// Offsets from the moment of resume, in rule-id order: 2 rules per batch.
	rows := fixture.Count(test, "SELECT count(*) FROM issue_wakeup WHERE id=ANY($1::uuid[]) AND enabled AND next_fire_at<=now()+interval '5 seconds'", ids)
	if rows != 2 {
		test.Errorf("%d one-shots released in the first batch, want 2", rows)
	}
	rows = fixture.Count(test, "SELECT count(*) FROM issue_wakeup WHERE id=ANY($1::uuid[]) AND enabled AND next_fire_at>now()+interval '15 seconds'", ids)
	if rows != 1 {
		test.Errorf("%d one-shots in the third batch, want 1", rows)
	}
	if count := fixture.Count(test, "SELECT count(*) FROM issue_wakeup WHERE id=ANY($1::uuid[]) AND enabled", ids); count != 5 {
		test.Errorf("%d of 5 one-shots survived the resume", count)
	}
}
