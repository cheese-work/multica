package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-10023 (CHE-9934 S3): a paused project takes moves in and out from an agent.
// Only a move-only body is intake; cancelled and completed still refuse every move.

func TestPausedProjectAgentMoveIntake(test *testing.T) {
	fixture := newTriageRunFixture(test)
	actorTask := dbfx.Task(test, fixture.agentID, testutil.Cols{"runtime_id": fixture.runtimeID, "status": "running"})

	cases := []struct {
		name        string
		source      string // project status of the issue's current project; "" = no project
		target      string // project status of the destination; "" = remove from project
		wantStatus  int
		wantRefused bool
	}{
		{name: "move in to paused", source: "in_progress", target: "paused", wantStatus: http.StatusOK},
		{name: "move paused to paused", source: "paused", target: "paused", wantStatus: http.StatusOK},
		// Moves to no project are not in this table: an agent move out of a project into
		// none can trip the CHE-2798 run-budget rebinding gate, which is not a pause refusal.
		{name: "move out of paused to active", source: "paused", target: "in_progress", wantStatus: http.StatusOK},
		{name: "move in to cancelled", source: "in_progress", target: "cancelled", wantStatus: http.StatusForbidden, wantRefused: true},
		{name: "move in to completed", source: "in_progress", target: "completed", wantStatus: http.StatusForbidden, wantRefused: true},
		{name: "move out of cancelled", source: "cancelled", target: "in_progress", wantStatus: http.StatusForbidden, wantRefused: true},
		{name: "move out of completed", source: "completed", target: "in_progress", wantStatus: http.StatusForbidden, wantRefused: true},
	}
	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			source := inactiveProject(test, testCase.source)
			target := ""
			var projectValue any
			if testCase.target != "" {
				target = inactiveProject(test, testCase.target)
				projectValue = target
			}
			issueID := fixture.issueFor(test, "", "paused intake move: "+testCase.name)
			dbfx.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issueID, source)

			request := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issueID,
				map[string]any{"project_id": projectValue, "suppress_run": true}), "id", issueID)
			response := testutil.Call(test, testHandler.UpdateIssue, asAgentActor(request, fixture.agentID, actorTask))
			response.Want(testCase.wantStatus)
			if testCase.wantRefused {
				if response.Map()["reason_code"] != "project_inactive" {
					test.Errorf("missing project_inactive refusal: %s", response.Text())
				}
				if got := issueProject(test, issueID); got != source {
					test.Errorf("refused move changed the project to %q, want %q", got, source)
				}
				return
			}
			if got := issueProject(test, issueID); got != target {
				test.Errorf("project = %q, want %q", got, target)
			}
		})
	}
}

func TestPausedProjectMoveWithOtherFieldIsRefused(test *testing.T) {
	fixture := newTriageRunFixture(test)
	actorTask := dbfx.Task(test, fixture.agentID, testutil.Cols{"runtime_id": fixture.runtimeID, "status": "running"})
	paused := inactiveProject(test, "paused")
	for name, body := range map[string]map[string]any{
		"move in with title":    {"project_id": paused, "title": "Moved and renamed", "suppress_run": true},
		"move in with status":   {"project_id": paused, "status": "in_progress", "suppress_run": true},
		"move in with assignee": {"project_id": paused, "assignee_type": "agent", "assignee_id": fixture.leaderID, "suppress_run": true},
	} {
		test.Run(name, func(test *testing.T) {
			source := inactiveProject(test, "in_progress")
			issueID := fixture.issueFor(test, "", "paused intake, other field")
			dbfx.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issueID, source)
			request := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issueID, body), "id", issueID)
			response := testutil.Call(test, testHandler.UpdateIssue, asAgentActor(request, fixture.agentID, actorTask))
			response.Want(http.StatusForbidden)
			if got := issueProject(test, issueID); got != source {
				test.Errorf("refused write moved the issue to %q", got)
			}
		})
	}
	// A move out of a paused source is move-only too: the same body with a title is refused.
	pausedSource := inactiveProject(test, "paused")
	issueID := fixture.issueFor(test, "", "paused source, move plus title")
	dbfx.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issueID, pausedSource)
	request := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issueID,
		map[string]any{"project_id": nil, "title": "Renamed while leaving"}), "id", issueID)
	testutil.Call(test, testHandler.UpdateIssue, asAgentActor(request, fixture.agentID, actorTask)).Want(http.StatusForbidden)
	if got := issueProject(test, issueID); got != pausedSource {
		test.Errorf("refused move-plus-title changed the project to %q", got)
	}
}

func TestPausedProjectBatchMoveIntake(test *testing.T) {
	fixture := newTriageRunFixture(test)
	source := inactiveProject(test, "paused")
	paused := inactiveProject(test, "paused")
	cancelled := inactiveProject(test, "cancelled")
	issueID := fixture.issueFor(test, "", "paused batch move")
	dbfx.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issueID, source)

	testutil.Call(test, testHandler.BatchUpdateIssues, asAgentActor(newRequest(http.MethodPut, "/api/issues/batch", map[string]any{
		"issue_ids": []string{issueID}, "updates": map[string]any{"project_id": paused},
	}), fixture.agentID, dbfx.Task(test, fixture.agentID, testutil.Cols{"runtime_id": fixture.runtimeID, "status": "running"}))).Want(http.StatusOK)
	if got := issueProject(test, issueID); got != paused {
		test.Fatalf("batch move into paused project: project = %q, want %q", got, paused)
	}

	testutil.Call(test, testHandler.BatchUpdateIssues, asAgentActor(newRequest(http.MethodPut, "/api/issues/batch", map[string]any{
		"issue_ids": []string{issueID}, "updates": map[string]any{"project_id": cancelled},
	}), fixture.agentID, dbfx.Task(test, fixture.agentID, testutil.Cols{"runtime_id": fixture.runtimeID, "status": "running"}))).Want(http.StatusForbidden)
	if got := issueProject(test, issueID); got != paused {
		test.Errorf("batch move into cancelled project changed the project to %q", got)
	}
}

func TestPausedProjectMoveRaceRefusesWhenTargetCloses(test *testing.T) {
	fixture := newTriageRunFixture(test)
	actorTask := dbfx.Task(test, fixture.agentID, testutil.Cols{"runtime_id": fixture.runtimeID, "status": "running"})
	source := inactiveProject(test, "in_progress")
	target := inactiveProject(test, "paused")
	issueID := fixture.issueFor(test, "", "paused move race")
	dbfx.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issueID, source)

	response := raceAgainst(test, func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), "UPDATE project SET status='cancelled' WHERE id=$1", target); err != nil {
			test.Fatal(err)
		}
	}, func() *testutil.Response {
		request := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issueID,
			map[string]any{"project_id": target, "suppress_run": true}), "id", issueID)
		return testutil.Call(test, testHandler.UpdateIssue, asAgentActor(request, fixture.agentID, actorTask))
	})
	response.Want(http.StatusForbidden)
	if got := issueProject(test, issueID); got != source {
		test.Errorf("move committed into a project that closed: project = %q, want %q", got, source)
	}
}

func TestPausedProjectRunningRunSurvivesMoveIn(test *testing.T) {
	fixture := newTriageRunFixture(test)
	source := inactiveProject(test, "in_progress")
	paused := inactiveProject(test, "paused")
	issueID := fixture.issueFor(test, "", "running run survives move-in")
	dbfx.Exec(test, "UPDATE issue SET project_id=$2 WHERE id=$1", issueID, source)
	runningTask := dbfx.Task(test, fixture.agentID, testutil.Cols{"runtime_id": fixture.runtimeID, "issue_id": issueID, "status": "running"})
	before := tasksOn(test, issueID)

	request := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issueID,
		map[string]any{"project_id": paused}), "id", issueID)
	testutil.Call(test, testHandler.UpdateIssue, asAgentActor(request, fixture.agentID, runningTask)).Want(http.StatusOK)

	if got := issueProject(test, issueID); got != paused {
		test.Errorf("project = %q, want %q", got, paused)
	}
	task, err := testHandler.Queries.GetAgentTask(context.Background(), parseUUID(runningTask))
	if err != nil {
		test.Fatal(err)
	}
	if task.Status != "running" {
		test.Errorf("move-in changed the running run to %s", task.Status)
	}
	if after := tasksOn(test, issueID); after != before {
		test.Errorf("move-in into a paused project started %d new run(s)", after-before)
	}
}
