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

// CHE-11089: While a project is paused, scheduler ticks (TickWorkspaces) freeze
// its issues' wakeups without firing or rolling next_fire_at / condition_state,
// exclude pending receipts from backlog warnings, and resume cleanly when the
// project returns to in_progress.
func TestPausedProjectWakeupsFreezeDuringTicksAndResumeCleanly(t *testing.T) {
	fixture, wakeups, issue, agent := conditionFixture(t)
	ctx := context.Background()
	wsUUID := util.MustParseUUID(fixture.WorkspaceID)

	projectID := fixture.Project(t, "Paused freeze project", testutil.Cols{"status": "in_progress"})
	everyIssue := parseTestUUID(t, fixture.Issue(t, "Paused recurring issue"))
	condIssue := parseTestUUID(t, fixture.Issue(t, "Paused condition issue"))
	fixture.Exec(t, "UPDATE issue SET project_id=$2, status='in_progress' WHERE id IN ($1, $3)", issue, projectID, everyIssue)
	fixture.Exec(t, "UPDATE issue SET project_id=$2, status='backlog' WHERE id=$1", condIssue, projectID)

	eventRule := wakeCreate(t, fixture, wakeups, issue, WakeupInput{
		AgentID:     agent,
		Kind:        "event",
		Mode:        "continuous",
		EventTypes:  []string{"comment.created"},
		Instruction: "Handle post-resume comments",
	})
	everyRule := wakeCreate(t, fixture, wakeups, everyIssue, WakeupInput{
		AgentID:         agent,
		Kind:            "every",
		IntervalSeconds: 600,
		Instruction:     "Periodic check",
	})
	condRule := wakeCreate(t, fixture, wakeups, condIssue, WakeupInput{
		AgentID:     agent,
		Kind:        "event",
		Condition:   condition(t, map[string]any{"type": "issue_field", "field": "status", "value": "todo"}),
		Instruction: "Wake when status reaches todo",
	})

	// Transition project to paused via UpdateProject.
	if _, err := wakeups.Tasks.UpdateProject(ctx, wsUUID, db.UpdateProjectParams{
		ID:     util.MustParseUUID(projectID),
		Status: pgtype.Text{String: "paused", Valid: true},
	}, false, nil); err != nil {
		t.Fatalf("pause project: %v", err)
	}

	// Make recurring and condition wakeups due while paused, and capture a comment event.
	frozenFireAt := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	fixture.Exec(t, "UPDATE issue_wakeup SET next_fire_at=$2 WHERE id IN ($1, $3)", everyRule.ID, frozenFireAt, condRule.ID)
	fixture.Comment(t, util.UUIDToString(issue), "comment while project is paused")

	// Run scheduler ticks while project is paused: nothing may fire or roll!
	tickWorkspace(t, fixture, wakeups)
	tickWorkspace(t, fixture, wakeups)

	for _, id := range []pgtype.UUID{eventRule.ID, everyRule.ID, condRule.ID} {
		if runs := wakeRuns(t, fixture, id); runs != 0 {
			t.Fatalf("wakeup %s started %d runs while project was paused, want 0", util.UUIDToString(id), runs)
		}
	}
	everyDuringPause, err := fixture.q.LocklessWakeup(ctx, everyRule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !everyDuringPause.NextFireAt.Time.UTC().Truncate(time.Microsecond).Equal(frozenFireAt) {
		t.Fatalf("everyRule next_fire_at rolled during paused tick: got %v, want frozen %v", everyDuringPause.NextFireAt.Time, frozenFireAt)
	}
	condDuringPause, err := fixture.q.LocklessWakeup(ctx, condRule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !condDuringPause.NextFireAt.Time.UTC().Truncate(time.Microsecond).Equal(frozenFireAt) {
		t.Fatalf("condRule next_fire_at rolled during paused tick: got %v, want frozen %v", condDuringPause.NextFireAt.Time, frozenFireAt)
	}

	// Pending input backlog groups exclude paused-project receipts.
	groups, err := fixture.q.ListPendingWakeupInputGroups(ctx, db.ListPendingWakeupInputGroupsParams{
		WorkspaceIds:  []pgtype.UUID{wsUUID},
		AfterWakeupID: pgtype.UUID{Valid: true},
		PageSize:      100,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if g.IssueID == issue {
			t.Fatalf("ListPendingWakeupInputGroups included paused-project wakeup %s", util.UUIDToString(g.WakeupID))
		}
	}

	// Resume project back to in_progress.
	var heldBaseline []func()
	resumingTasks := &TaskService{
		Queries:              wakeups.Tasks.Queries,
		Bus:                  wakeups.Tasks.Bus,
		TxStarter:            wakeups.Tasks.TxStarter,
		startProjectBaseline: func(run func()) { heldBaseline = append(heldBaseline, run) },
	}
	if _, err := resumingTasks.UpdateProject(ctx, wsUUID, db.UpdateProjectParams{
		ID:     util.MustParseUUID(projectID),
		Status: pgtype.Text{String: "in_progress", Valid: true},
	}, false, nil); err != nil {
		t.Fatalf("resume project: %v", err)
	}
	for _, run := range heldBaseline {
		run()
	}

	// Pause-time comment was not replayed, and last_error cleared on all enabled wakeups.
	tickWorkspace(t, fixture, wakeups)
	for _, id := range []pgtype.UUID{eventRule.ID, everyRule.ID, condRule.ID} {
		stored, err := fixture.q.LocklessWakeup(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if stored.LastError.Valid {
			t.Fatalf("wakeup %s kept last_error=%q after project resumed", util.UUIDToString(id), stored.LastError.String)
		}
		if runs := wakeRuns(t, fixture, id); runs != 0 {
			t.Fatalf("wakeup %s replayed %d pause-time runs on resume, want 0", util.UUIDToString(id), runs)
		}
	}

	// Post-resume event, condition transition, and next recurring slot all fire cleanly!
	fixture.Comment(t, util.UUIDToString(issue), "comment after project resumed")
	fixture.Exec(t, "UPDATE issue SET status='todo' WHERE id=$1", condIssue)
	fixture.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id IN ($1, $2)", everyRule.ID, condRule.ID)
	tickWorkspace(t, fixture, wakeups)

	for name, id := range map[string]pgtype.UUID{
		"event":     eventRule.ID,
		"every":     everyRule.ID,
		"condition": condRule.ID,
	} {
		if runs := wakeRuns(t, fixture, id); runs != 1 {
			t.Fatalf("%s wakeup fired %d times after resume, want 1", name, runs)
		}
	}
}
