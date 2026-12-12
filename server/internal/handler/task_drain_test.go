package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func drainRequest(t *testing.T, body map[string]any) *testutil.Response {
	t.Helper()
	return testutil.Call(t, testHandler.DrainTasks, newRequest(http.MethodPost, "/api/tasks/graceful-stop", body))
}

func drainTaskStatus(t *testing.T, taskID string) string {
	t.Helper()
	var status string
	if err := testPool.QueryRow(context.Background(),
		`SELECT status FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// secondDrainTarget adds a running, steerable turn on another issue of the same agent.
func secondDrainTarget(t *testing.T, f supplementFixture) (issueID, taskID string) {
	t.Helper()
	issueID = dbfx.Issue(t, "drain second issue")
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1 AND author_type = 'system'`, issueID)
	taskID = dbfx.Task(t, f.agentID, testutil.Cols{
		"issue_id": issueID, "runtime_id": f.runtimeID, "status": "running", "started_at": testutil.Raw("now()"),
	})
	dbfx.Exec(t, `
		INSERT INTO task_supplement_capability (task_id, workspace_id, issue_id, capability)
		VALUES ($1, $2, $3, $4)
	`, taskID, testWorkspaceID, issueID, protocol.DaemonCapabilityTaskSupplementV1)
	dbfx.Cleanup(t, `DELETE FROM task_supplement_capability WHERE task_id = $1`, taskID)
	dbfx.Cleanup(t, `DELETE FROM task_supplement WHERE task_id = $1`, taskID)
	return issueID, taskID
}

func TestDrainTasksRejectsMissingOrMixedScope(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", true)
	drainRequest(t, map[string]any{}).Want(http.StatusBadRequest)
	drainRequest(t, map[string]any{"all": true, "agent_id": f.agentID}).Want(http.StatusBadRequest)
	drainRequest(t, map[string]any{"issue_ids": []string{f.issueID}, "all": true}).Want(http.StatusBadRequest)
	if got := steerCount(t, f.taskID); got != 0 {
		t.Fatalf("steering messages after rejected requests = %d, want 0", got)
	}
}

func TestDrainTasksByIssueSteersOnlyThatIssueAndIsIdempotent(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", true)
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1 AND author_type = 'system'`, f.issueID)
	_, otherTask := secondDrainTarget(t, f)

	var resp drainTasksResponse
	drainRequest(t, map[string]any{"issue_ids": []string{f.issueID}}).Want(http.StatusOK).JSON(&resp)
	if resp.Steered != 1 || len(resp.TaskIDs) != 1 || resp.TaskIDs[0] != f.taskID {
		t.Fatalf("response = %+v, want only task %s", resp, f.taskID)
	}
	if got := steerCount(t, f.taskID); got != 1 {
		t.Fatalf("target steering messages = %d, want 1", got)
	}
	if got := steerCount(t, otherTask); got != 0 {
		t.Fatalf("out-of-scope task steering messages = %d, want 0", got)
	}

	drainRequest(t, map[string]any{"issue_ids": []string{f.issueID}}).Want(http.StatusOK).JSON(&resp)
	if resp.Steered != 0 {
		t.Fatalf("repeat drain steered %d, want 0", resp.Steered)
	}
	if got := steerCount(t, f.taskID); got != 1 {
		t.Fatalf("steering messages after repeat = %d, want still 1", got)
	}
}

func TestDrainTasksByAgentSteersEveryRunningTurnWithoutCancelling(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", true)
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1 AND author_type = 'system'`, f.issueID)
	_, otherTask := secondDrainTarget(t, f)

	var resp drainTasksResponse
	drainRequest(t, map[string]any{"agent_id": f.agentID}).Want(http.StatusOK).JSON(&resp)
	if resp.Steered != 2 {
		t.Fatalf("steered %d turns, want 2", resp.Steered)
	}
	for _, id := range []string{f.taskID, otherTask} {
		if got := steerCount(t, id); got != 1 {
			t.Fatalf("task %s steering messages = %d, want 1", id, got)
		}
		// A graceful stop is not a cancel: the turn keeps running until it winds down.
		if got := drainTaskStatus(t, id); got != "running" {
			t.Fatalf("task %s status = %q, want running", id, got)
		}
	}
}

func TestDrainTasksAllSkipsNonSupplementableTurns(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", false)
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1 AND author_type = 'system'`, f.issueID)
	var resp drainTasksResponse
	drainRequest(t, map[string]any{"all": true}).Want(http.StatusOK).JSON(&resp)
	for _, id := range resp.TaskIDs {
		if id == f.taskID {
			t.Fatalf("non-supplementable task %s was steered", id)
		}
	}
	if got := steerCount(t, f.taskID); got != 0 {
		t.Fatalf("steering messages = %d, want 0", got)
	}
}

func TestDrainTasksWritesAuditRow(t *testing.T) {
	f := newSupplementFixture(t, "claude", "running", true)
	dbfx.Cleanup(t, `DELETE FROM comment WHERE issue_id = $1 AND author_type = 'system'`, f.issueID)
	drainRequest(t, map[string]any{"agent_id": f.agentID}).Want(http.StatusOK)
	var n int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM workspace_audit_event WHERE workspace_id = $1 AND kind = 'workspace.tasks.graceful_stop'
		 AND after->>'scope' = 'agent'`, testWorkspaceID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("audit rows = %d, want at least 1", n)
	}
}

func TestDrainTasksUnknownIssueIs404(t *testing.T) {
	newSupplementFixture(t, "claude", "running", true)
	drainRequest(t, map[string]any{"issue_ids": []string{"00000000-0000-0000-0000-000000000001"}}).Want(http.StatusNotFound)
}
