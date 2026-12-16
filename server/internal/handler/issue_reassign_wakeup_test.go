package handler

import (
	"context"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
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
	// CHE-12534: the reassignment also stops A's other unfinished runs on the
	// issue, queued from a comment or running.
	if got := taskStatus(t, commentTaskA); got != "cancelled" {
		t.Fatalf("A's comment-triggered task must stop, got %q", got)
	}
	if got := taskStatus(t, runningA); got != "cancelled" {
		t.Fatalf("A's running task must stop, got %q", got)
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

func wakeupTaskAgent(t *testing.T, wakeupID string) (taskID, agentID, status string) {
	t.Helper()
	err := testPool.QueryRow(context.Background(), `SELECT id::text, agent_id::text, status FROM agent_task_queue
		WHERE context->>'wakeup_id' = $1 ORDER BY created_at DESC LIMIT 1`, wakeupID).Scan(&taskID, &agentID, &status)
	if err != nil {
		t.Fatalf("wakeup task: %v", err)
	}
	return
}

func insertFinishedSourceTask(t *testing.T, agentID, issueID string) string {
	t.Helper()
	id := insertRunningIssueTask(t, agentID, issueID)
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func insertTimedSelfWakeup(t *testing.T, issueID, agentID, sourceTaskID string) string {
	t.Helper()
	var id string
	if err := testPool.QueryRow(context.Background(), `INSERT INTO issue_wakeup
		(id, workspace_id, issue_id, agent_id, created_by, source_task_id, instruction, kind, mode, next_fire_at, expires_at, on_timeout)
		VALUES (gen_random_uuid(), $1, $2, $3, $5, NULLIF($4,'')::uuid, 'continue', 'at', 'once', now() - interval '1 second', now() + interval '2 days', 'wake')
		RETURNING id::text`, testWorkspaceID, issueID, agentID, sourceTaskID, testUserID).Scan(&id); err != nil {
		t.Fatalf("insert timed wakeup: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue_wakeup_receipt WHERE wakeup_id=$1`, id)
		testPool.Exec(context.Background(), `DELETE FROM issue_wakeup WHERE id=$1`, id)
	})
	return id
}

func dispatchWakeup(t *testing.T, id string) {
	t.Helper()
	svc := &service.IssueWakeupService{Tasks: testHandler.TaskService}
	if err := svc.DispatchRule(context.Background(), util.MustParseUUID(testWorkspaceID), util.MustParseUUID(id)); err != nil {
		t.Fatalf("DispatchRule: %v", err)
	}
}

// Dispatch -> reassign -> claim: a firing already queued for A must not be lost.
// It is cancelled for A and delivered once to B.
func TestReassignAfterDispatchDeliversFiringToNewAssignee(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	a := createHandlerTestAgent(t, "FireMoveA", []byte("[]"))
	b := createHandlerTestAgent(t, "FireMoveB", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, a, 92122, "reassign-fire")
	src := insertFinishedSourceTask(t, a, issueID)
	w := insertTimedSelfWakeup(t, issueID, a, src)

	dispatchWakeup(t, w)
	firstTask, firstAgent, st := wakeupTaskAgent(t, w)
	if firstAgent != a || st != "queued" {
		t.Fatalf("setup: first firing agent=%s status=%s", firstAgent, st)
	}

	reassignIssueToAgent(t, issueID, b)
	if got := taskStatus(t, firstTask); got != "cancelled" {
		t.Fatalf("A's queued firing must be cancelled, got %q", got)
	}
	// B's own assignment run goes first; the retained firing follows it.
	testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1 AND agent_id=$2 AND status IN ('queued','dispatched')`, issueID, b)
	dispatchWakeup(t, w)
	taskID, agentID, st := wakeupTaskAgent(t, w)
	if taskID == firstTask || agentID != b || st != "queued" {
		t.Fatalf("firing must be re-delivered to B once: task=%s agent=%s status=%s", taskID, agentID, st)
	}
	var n int
	testPool.QueryRow(context.Background(), `SELECT count(*) FROM agent_task_queue WHERE context->>'wakeup_id'=$1 AND status='queued'`, w).Scan(&n)
	if n != 1 {
		t.Fatalf("exactly one queued firing expected, got %d", n)
	}
}

// A wakeup already stale (issue reassigned without the write hook) is resolved
// to the current assignee at dispatch; an explicit cross-agent target is not.
func TestDispatchResolvesStaleSelfWakeupButKeepsExplicitTarget(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	a := createHandlerTestAgent(t, "StaleA", []byte("[]"))
	b := createHandlerTestAgent(t, "StaleB", []byte("[]"))
	c := createHandlerTestAgent(t, "StaleC", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, a, 92123, "stale-wakeup")
	src := insertFinishedSourceTask(t, a, issueID)
	self := insertTimedSelfWakeup(t, issueID, a, src)
	cross := insertTimedSelfWakeup(t, issueID, c, src) // created by A's run, aimed at C
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET assignee_id=$2 WHERE id=$1`, issueID, b); err != nil {
		t.Fatal(err)
	}

	dispatchWakeup(t, self) // first pass moves the rule
	dispatchWakeup(t, self) // second pass fires it
	if _, agentID, st := wakeupTaskAgent(t, self); agentID != b || st != "queued" {
		t.Fatalf("stale self-wakeup must run on B: agent=%s status=%s", agentID, st)
	}
	dispatchWakeup(t, cross)
	if _, agentID, _ := wakeupTaskAgent(t, cross); agentID != c {
		t.Fatalf("explicit cross-agent wakeup must stay on C, got %s", agentID)
	}
}

func claimableFor(t *testing.T, agentID, issueID string) int {
	t.Helper()
	var n int
	testPool.QueryRow(context.Background(), `SELECT count(*) FROM agent_task_queue WHERE agent_id=$1 AND issue_id=$2 AND status IN ('queued','dispatched')`, agentID, issueID).Scan(&n)
	return n
}

// Stale wakeup whose old agent was archived: it still reaches the new assignee.
func TestDispatchStaleWakeupWithArchivedOldAgent(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	a := createHandlerTestAgent(t, "ArchStaleA", []byte("[]"))
	b := createHandlerTestAgent(t, "ArchStaleB", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, a, 92124, "stale-archived")
	src := insertFinishedSourceTask(t, a, issueID)
	w := insertTimedSelfWakeup(t, issueID, a, src)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET assignee_id=$2 WHERE id=$1`, issueID, b); err != nil {
		t.Fatal(err)
	}
	testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='cancelled' WHERE issue_id=$1 AND agent_id=$2 AND status IN ('queued','dispatched')`, issueID, a)
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET archived_at=now() WHERE id=$1`, a); err != nil {
		t.Fatal(err)
	}
	dispatchWakeup(t, w)
	testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1 AND agent_id=$2 AND status IN ('queued','dispatched')`, issueID, b)
	dispatchWakeup(t, w)
	if _, agentID, st := wakeupTaskAgent(t, w); agentID != b || st != "queued" {
		t.Fatalf("archived-A wakeup must run on B: agent=%s status=%s", agentID, st)
	}
	if n := claimableFor(t, a, issueID); n != 0 {
		t.Fatalf("archived A must have no claimable run, got %d", n)
	}
}

// Stale wakeup with a queued run of the old agent: the run is withdrawn (not
// claimable by A) and the firing is delivered once to the new assignee.
func TestDispatchStaleWakeupWithQueuedOldAgentRun(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	a := createHandlerTestAgent(t, "QueuedStaleA", []byte("[]"))
	b := createHandlerTestAgent(t, "QueuedStaleB", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, a, 92125, "stale-queued")
	src := insertFinishedSourceTask(t, a, issueID)
	w := insertTimedSelfWakeup(t, issueID, a, src)
	dispatchWakeup(t, w)
	oldTask, oldAgent, st := wakeupTaskAgent(t, w)
	if oldAgent != a || st != "queued" {
		t.Fatalf("setup: agent=%s status=%s", oldAgent, st)
	}
	// Reassign without the write hook, so only dispatch can resolve it.
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET assignee_id=$2 WHERE id=$1`, issueID, b); err != nil {
		t.Fatal(err)
	}
	dispatchWakeup(t, w)
	if got := taskStatus(t, oldTask); got != "cancelled" {
		t.Fatalf("A's queued wakeup run must be withdrawn, got %q", got)
	}
	testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1 AND agent_id=$2 AND status IN ('queued','dispatched')`, issueID, b)
	dispatchWakeup(t, w)
	taskID, agentID, st := wakeupTaskAgent(t, w)
	if taskID == oldTask || agentID != b || st != "queued" {
		t.Fatalf("firing must reach B once: task=%s agent=%s status=%s", taskID, agentID, st)
	}
	if n := claimableFor(t, a, issueID); n != 0 {
		t.Fatalf("A must have no claimable run, got %d", n)
	}
}
