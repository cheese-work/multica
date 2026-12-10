package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// CHE-12142: reassigning an issue from agent A to agent B must not leave A's
// pending issue-scoped work behind. A's wakeups that follow the issue move to
// B, A's unstarted work on the issue is cancelled, and everything that is
// running or explicitly aimed at another agent is left alone.

func insertReassignWakeup(t *testing.T, issueID, agentID string) string {
	t.Helper()
	var id string
	if err := testPool.QueryRow(context.Background(), `INSERT INTO issue_wakeup
		(id, workspace_id, issue_id, agent_id, created_by, instruction, kind, mode, condition, expires_at, on_timeout)
		VALUES (gen_random_uuid(), $1, $2, $3, $3, 'continue', 'event', 'once',
		 '{"type":"other_issue","issue_id":"`+issueID+`","state":"done"}'::jsonb, now() + interval '2 days', 'wake')
		RETURNING id::text`, testWorkspaceID, issueID, agentID).Scan(&id); err != nil {
		t.Fatalf("insert wakeup: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue_wakeup WHERE id=$1`, id) })
	return id
}

func insertQueuedIssueTask(t *testing.T, agentID, issueID, evidenceKind, wakeupID string) string {
	t.Helper()
	ctxJSON := `{}`
	if wakeupID != "" {
		ctxJSON = `{"wakeup_id":"` + wakeupID + `"}`
	}
	// The pending-task index allows one queued run per (issue, agent, thread):
	// comment runs need a real comment to get a thread of their own.
	commentID := ""
	if evidenceKind == "comment" {
		if err := testPool.QueryRow(context.Background(), `INSERT INTO comment (workspace_id, issue_id, author_type, author_id, content)
			VALUES ($1,$2,'member',$3,'reassign test') RETURNING id::text`, testWorkspaceID, issueID, testUserID).Scan(&commentID); err != nil {
			t.Fatalf("insert comment: %v", err)
		}
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM comment WHERE id=$1`, commentID) })
	}
	var id string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, issue_id, trigger_evidence_kind, context, trigger_comment_id)
		VALUES ($1, (SELECT runtime_id FROM agent WHERE id = $1), 'queued', 0, $2, NULLIF($3,''), $4::jsonb, NULLIF($5,'')::uuid)
		RETURNING id`, agentID, issueID, evidenceKind, ctxJSON, commentID).Scan(&id); err != nil {
		t.Fatalf("insert queued task: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, id) })
	return id
}

func wakeupAgent(t *testing.T, id string) string {
	t.Helper()
	var a string
	if err := testPool.QueryRow(context.Background(), `SELECT agent_id::text FROM issue_wakeup WHERE id=$1`, id).Scan(&a); err != nil {
		t.Fatal(err)
	}
	return a
}

func reassignIssueToAgent(t *testing.T, issueID, agentID string) {
	t.Helper()
	w := httptest.NewRecorder()
	req := newRequest("PUT", "/api/issues/"+issueID, map[string]any{"assignee_type": "agent", "assignee_id": agentID})
	req = withURLParam(req, "id", issueID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue reassign: %d: %s", w.Code, w.Body.String())
	}
}

func TestReassignRepointsWakeupsAndDrainsOldQueuedWork(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	a := createHandlerTestAgent(t, "ReassignWakeA", []byte("[]"))
	b := createHandlerTestAgent(t, "ReassignWakeB", []byte("[]"))
	c := createHandlerTestAgent(t, "ReassignWakeC", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, a, 92120, "reassign-wakeup")

	wakeA := insertReassignWakeup(t, issueID, a)
	wakeC := insertReassignWakeup(t, issueID, c) // explicit cross-agent target
	assignA := insertQueuedIssueTask(t, a, issueID, "issue_assignment", "")
	wakeTaskA := insertQueuedIssueTask(t, a, issueID, "", wakeA)
	commentTaskA := insertQueuedIssueTask(t, a, issueID, "comment", "")
	runningA := insertRunningIssueTask(t, a, issueID)

	reassignIssueToAgent(t, issueID, b)

	if got := wakeupAgent(t, wakeA); got != b {
		t.Fatalf("A's wakeup must follow the issue to B: agent_id=%s want %s", got, b)
	}
	if got := wakeupAgent(t, wakeC); got != c {
		t.Fatalf("wakeup aimed at third agent must stay: agent_id=%s want %s", got, c)
	}
	if got := taskStatus(t, assignA); got != "cancelled" {
		t.Fatalf("A's queued assignment task must be cancelled, got %q", got)
	}
	if got := taskStatus(t, wakeTaskA); got != "cancelled" {
		t.Fatalf("A's queued task from the repointed wakeup must be cancelled, got %q", got)
	}
	if got := taskStatus(t, commentTaskA); got != "queued" {
		t.Fatalf("A's comment-triggered task must survive, got %q", got)
	}
	if got := taskStatus(t, runningA); got != "running" {
		t.Fatalf("A's running task must survive (MUL-4113), got %q", got)
	}
}

func TestReassignToMemberRepointsNothing(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	a := createHandlerTestAgent(t, "ReassignWakeMemA", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, a, 92121, "reassign-wakeup-member")
	wakeA := insertReassignWakeup(t, issueID, a)
	assignA := insertQueuedIssueTask(t, a, issueID, "issue_assignment", "")

	w := httptest.NewRecorder()
	req := newRequest("PUT", "/api/issues/"+issueID, map[string]any{"assignee_type": "member", "assignee_id": testUserID})
	req = withURLParam(req, "id", issueID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue: %d: %s", w.Code, w.Body.String())
	}
	if got := wakeupAgent(t, wakeA); got != a {
		t.Fatalf("no agent to follow: wakeup must stay on A, got %s", got)
	}
	if got := taskStatus(t, assignA); got != "cancelled" {
		t.Fatalf("A's queued assignment task must still be cancelled, got %q", got)
	}
}
