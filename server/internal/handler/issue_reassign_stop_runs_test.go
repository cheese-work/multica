package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12534: changing an issue's assignee stops the previous assignee's active
// runs by default, whatever route the change takes. stop_previous_assignee_runs
// set to false keeps them.

type reassignFixture struct {
	issueID, previous, previousRun, runtimeID, handler string
}

func newReassignFixture(t *testing.T, status string) reassignFixture {
	t.Helper()
	seedTestCatalog(t)
	f := reassignFixture{handler: seededReadyAgentID(t)}
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, f.handler).Scan(&f.runtimeID)
	f.previous = dbfx.Agent(t, "Reassign previous "+workflowTestSuffix(), f.runtimeID)
	projectID := deliveryProject(t, "Reassign project "+workflowTestSuffix(), f.handler)
	f.issueID = dbfx.Issue(t, "reassign stop runs", testutil.Cols{
		"project_id": projectID, "status": status, "assignee_type": "agent", "assignee_id": f.previous,
	})
	f.previousRun = dbfx.Task(t, f.previous, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "running"})
	return f
}

func TestReassignStopsPreviousAssigneeRunsByDefault(t *testing.T) {
	for _, writer := range issueWriters {
		t.Run("direct agent to agent/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			next := dbfx.Agent(t, "Reassign next "+workflowTestSuffix(), f.runtimeID)
			writer.write(t, f.issueID, map[string]any{"assignee_type": "agent", "assignee_id": next}, nil).Want(http.StatusOK)
			if got := taskStatus(t, f.previousRun); got != "cancelled" {
				t.Fatalf("previous assignee's run = %q, want cancelled", got)
			}
		})
		t.Run("opt out keeps the run/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			next := dbfx.Agent(t, "Reassign next "+workflowTestSuffix(), f.runtimeID)
			writer.write(t, f.issueID, map[string]any{"assignee_type": "agent", "assignee_id": next, "stop_previous_assignee_runs": false}, nil).Want(http.StatusOK)
			if got := taskStatus(t, f.previousRun); got != "running" {
				t.Fatalf("previous assignee's run = %q, want running", got)
			}
		})
		t.Run("to a member/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			writer.write(t, f.issueID, map[string]any{"assignee_type": "member", "assignee_id": testUserID}, nil).Want(http.StatusOK)
			if got := taskStatus(t, f.previousRun); got != "cancelled" {
				t.Fatalf("previous assignee's run = %q, want cancelled", got)
			}
		})
		t.Run("unassign/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			writer.write(t, f.issueID, map[string]any{"assignee_type": nil, "assignee_id": nil}, nil).Want(http.StatusOK)
			if got := taskStatus(t, f.previousRun); got != "cancelled" {
				t.Fatalf("previous assignee's run = %q, want cancelled", got)
			}
		})
		t.Run("workflow handoff with the flag omitted/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			// The caller's own run on the issue is the one making this write.
			callerRun := dbfx.Task(t, f.handler, testutil.Cols{
				"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "running", "workflow_step": "todo",
			})
			headers := map[string]string{"X-Actor-Source": "task_token", "X-Agent-ID": f.handler, "X-Task-ID": callerRun}
			// Entering in_progress hands the issue to the project workflow's handler.
			writer.write(t, f.issueID, map[string]any{"status": "in_progress"}, headers).Want(http.StatusOK)
			if got := taskStatus(t, f.previousRun); got != "cancelled" {
				t.Fatalf("previous assignee's run = %q, want cancelled", got)
			}
			if got := taskStatus(t, callerRun); got != "running" {
				t.Fatalf("the caller's own run = %q, want running", got)
			}
		})
		t.Run("the calling previous assignee keeps its own run and loses the others/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			// The previous assignee is a squad. Its leader makes the write from
			// inside its own run; another agent has a run on the squad's behalf.
			squad := dbfx.Squad(t, "Reassign squad "+workflowTestSuffix(), f.previous)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'squad', assignee_id = $2 WHERE id = $1`, f.issueID, squad)
			callerRun := dbfx.Task(t, f.previous, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "running", "squad_id": squad})
			memberAgent := dbfx.Agent(t, "Reassign squad member "+workflowTestSuffix(), f.runtimeID)
			otherRun := dbfx.Task(t, memberAgent, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "running", "squad_id": squad})
			headers := map[string]string{"X-Actor-Source": "task_token", "X-Agent-ID": f.previous, "X-Task-ID": callerRun}
			// Entering in_progress hands the issue to the project workflow's handler.
			writer.write(t, f.issueID, map[string]any{"status": "in_progress"}, headers).Want(http.StatusOK)
			if got := taskStatus(t, callerRun); got != "running" {
				t.Fatalf("the caller's own run = %q, want running", got)
			}
			if got := taskStatus(t, otherRun); got != "cancelled" {
				t.Fatalf("the squad's other run = %q, want cancelled", got)
			}
		})
		t.Run("a write that keeps the assignee leaves the run/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			writer.write(t, f.issueID, map[string]any{"priority": "high"}, nil).Want(http.StatusOK)
			if got := taskStatus(t, f.previousRun); got != "running" {
				t.Fatalf("assignee's run = %q, want running", got)
			}
		})
	}
}

func TestRouteOwnerChangeStopsPreviousAssigneeRunsByDefault(t *testing.T) {
	cases := []struct {
		name string
		over map[string]any
		want string
	}{
		{"default", nil, "cancelled"},
		{"opt out", map[string]any{"stop_previous_assignee_runs": false}, "running"},
	}
	for _, tc := range cases {
		t.Run("handoff/"+tc.name, func(t *testing.T) {
			c := newRouteCase(t)
			previous := c.otherAgent(t)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, c.issueID, previous)
			run := dbfx.Task(t, previous, testutil.Cols{"issue_id": c.issueID, "runtime_id": c.runtimeID, "status": "running"})
			c.route(t, routeBody("in_review", tc.over), nil).Want(http.StatusOK)
			if got := taskStatus(t, run); got != tc.want {
				t.Fatalf("previous assignee's run = %q, want %q", got, tc.want)
			}
		})
		t.Run("owner/"+tc.name, func(t *testing.T) {
			c := newRouteCase(t)
			previous := c.otherAgent(t)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, c.issueID, previous)
			run := dbfx.Task(t, previous, testutil.Cols{"issue_id": c.issueID, "runtime_id": c.runtimeID, "status": "running"})
			over := map[string]any{"owner_type": "member", "owner_id": testUserID}
			for k, v := range tc.over {
				over[k] = v
			}
			c.route(t, routeBody("in_progress", over), nil).Want(http.StatusOK)
			if got := taskStatus(t, run); got != tc.want {
				t.Fatalf("previous assignee's run = %q, want %q", got, tc.want)
			}
		})
	}
}

// CHE-12369 / CHE-12534: a queued run that absorbed a person's comment or
// mention holds the only copy of it, so the default stop keeps it. The running
// run still goes; stop_previous_assignee_runs=false keeps
// everything.
func TestReassignStopKeepsQueuedRunThatAbsorbedAComment(t *testing.T) {
	for _, writer := range issueWriters {
		t.Run("default/"+writer.name, func(t *testing.T) {
			f := newReassignFixture(t, "todo")
			absorbing := dbfx.Task(t, f.previous, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "queued"})
			commentID := dbfx.Comment(t, f.issueID, "mention to keep")
			dbfx.Exec(t, `UPDATE agent_task_queue SET coalesced_comment_ids = ARRAY[$2::uuid] WHERE id = $1`, absorbing, commentID)
			next := dbfx.Agent(t, "Reassign next "+workflowTestSuffix(), f.runtimeID)
			writer.write(t, f.issueID, map[string]any{"assignee_type": "agent", "assignee_id": next}, nil).Want(http.StatusOK)
			if got := taskStatus(t, f.previousRun); got != "cancelled" {
				t.Fatalf("running run = %q, want cancelled", got)
			}
			if got := taskStatus(t, absorbing); got != "queued" {
				t.Fatalf("queued run that absorbed a comment = %q, want queued", got)
			}
		})
	}
}
