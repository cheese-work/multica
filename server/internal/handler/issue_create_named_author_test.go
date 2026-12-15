package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12527: a create that names an agent for an author step keeps it, so the
// capability-routing author gets no run, and a reassignment withdraws the
// queued assignment run the former assignee never started.

func createAuthorStepIssue(t *testing.T, c authorCase, assignee string) string {
	t.Helper()
	body := map[string]any{
		"title":      "feat(x): named author " + workflowTestSuffix(),
		"status":     "in_progress",
		"project_id": c.projectID,
	}
	if assignee != "" {
		body["assignee_type"] = "agent"
		body["assignee_id"] = assignee
	}
	resp := testutil.Call(t, testHandler.CreateIssue, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, body))
	resp.Want(http.StatusCreated)
	var created struct {
		ID string `json:"id"`
	}
	resp.JSON(&created)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, util.MustParseUUID(created.ID))
	})
	return created.ID
}

func TestCreateIssueNamingAnAgentKeepsItForAnAuthorStep(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)

	issueID := createAuthorStepIssue(t, c, c.person)

	if got := createdIssueAssignee(t, issueID); got != c.person {
		t.Fatalf("assignee = %q, want the named agent %q", got, c.person)
	}
	if steps := pendingStepRuns(t, issueID, c.person); len(steps) != 1 {
		t.Fatalf("pending runs for the named agent = %v, want one", steps)
	}
	if steps := pendingStepRuns(t, issueID, c.authorID); len(steps) != 0 {
		t.Fatalf("pending runs for the routing author = %v, want none", steps)
	}
	if typ, id, found := authorOf(t, issueID); !found || typ != "agent" || id != c.person {
		t.Fatalf("sticky author = (%s, %s, found=%v), want the named agent %s", typ, id, found, c.person)
	}
}

func TestCreateIssueWithoutAssigneeStillRoutesToTheAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)

	issueID := createAuthorStepIssue(t, c, "")

	if got := createdIssueAssignee(t, issueID); got != c.authorID {
		t.Fatalf("assignee = %q, want the routing author %q", got, c.authorID)
	}
	if steps := pendingStepRuns(t, issueID, c.authorID); len(steps) != 1 {
		t.Fatalf("pending runs for the routing author = %v, want one", steps)
	}
}

func queuedTaskFailureReason(t *testing.T, issueID, agentID string) (status, reason string) {
	t.Helper()
	dbfx.QueryRow(t, `SELECT status, COALESCE(failure_reason, '') FROM agent_task_queue
		WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`, issueID, agentID).Scan(&status, &reason)
	return status, reason
}

func TestReassignWithdrawsTheFormerAssigneesQueuedStepRun(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	issueID := createAuthorStepIssue(t, c, "")
	if steps := pendingStepRuns(t, issueID, c.authorID); len(steps) != 1 {
		t.Fatalf("setup: pending runs for the routing author = %v, want one", steps)
	}

	updateIssueForTest(t, issueID, map[string]any{"assignee_type": "agent", "assignee_id": c.person}).Want(http.StatusOK)

	if steps := pendingStepRuns(t, issueID, c.authorID); len(steps) != 0 {
		t.Fatalf("pending runs for the former assignee = %v, want none", steps)
	}
	if status, reason := queuedTaskFailureReason(t, issueID, c.authorID); status != "cancelled" || reason != "superseded_by_reassignment" {
		t.Fatalf("former assignee's run = (%s, %s), want cancelled / superseded_by_reassignment", status, reason)
	}
	if steps := pendingStepRuns(t, issueID, c.person); len(steps) != 1 {
		t.Fatalf("pending runs for the new assignee = %v, want one", steps)
	}
}

// CHE-12534: a reassignment stops the former assignee's started run by default.
// stop_previous_assignee_runs=false is the opt-out that keeps it running.
func startedStepRunAfterReassign(t *testing.T, extra map[string]any) string {
	t.Helper()
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	issueID := createAuthorStepIssue(t, c, "")
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE issue_id = $1 AND agent_id = $2`, issueID, c.authorID)

	body := map[string]any{"assignee_type": "agent", "assignee_id": c.person}
	for k, v := range extra {
		body[k] = v
	}
	updateIssueForTest(t, issueID, body).Want(http.StatusOK)

	status, _ := queuedTaskFailureReason(t, issueID, c.authorID)
	return status
}

func TestReassignStopsARunThatAlreadyStartedByDefault(t *testing.T) {
	if status := startedStepRunAfterReassign(t, nil); status != "cancelled" {
		t.Fatalf("former assignee's started run = %s, want cancelled", status)
	}
}

func TestReassignKeepsARunThatAlreadyStartedWhenOptedOut(t *testing.T) {
	if status := startedStepRunAfterReassign(t, map[string]any{"stop_previous_assignee_runs": false}); status != "running" {
		t.Fatalf("former assignee's started run = %s, want running", status)
	}
}
