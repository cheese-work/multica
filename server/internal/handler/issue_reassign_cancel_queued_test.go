package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12369: a reassignment cancels the previous owner's still-queued
// assignment-level runs, and nothing else. The #4963 / MUL-4113 guarantee that
// a reassignment never cancels in-flight work stays (see
// issue_reassign_no_cancel_test.go); these tests pin its boundary.

// insertQueuedPriorOwnerTask inserts a queued task for the agent on the issue.
// kind is "assignment" (a status handoff run: its trigger is the handoff
// comment, with no wakeup, no absorbed comments and no trigger evidence, so no
// cleanup other than the prior-owner cancel (CHE-12369) can cancel it),
// "comment" (a person's comment triggered it) or "wakeup".
func insertQueuedPriorOwnerTask(t *testing.T, agentID, issueID, kind string) string {
	t.Helper()
	cols, vals := "", ""
	switch kind {
	case "assignment", "comment":
		var commentID string
		if err := testPool.QueryRow(context.Background(), `
			INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type)
			VALUES ($1, $2, 'member', $3, 'please look', 'comment') RETURNING id
		`, issueID, testWorkspaceID, testUserID).Scan(&commentID); err != nil {
			t.Fatalf("insert comment: %v", err)
		}
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM comment WHERE id = $1`, commentID) })
		cols, vals = ", trigger_comment_id", ", '"+commentID+"'"
		if kind == "assignment" {
			cols, vals = cols+", trigger_kind", vals+", 'status_handoff'"
		}
	case "wakeup":
		cols, vals = ", context", `, jsonb_build_object('wakeup_id', gen_random_uuid()::text)`
	}
	var taskID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, issue_id`+cols+`)
		VALUES ($1, (SELECT runtime_id FROM agent WHERE id = $1), 'queued', 0, $2`+vals+`)
		RETURNING id
	`, agentID, issueID).Scan(&taskID); err != nil {
		t.Fatalf("insert queued task: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, taskID) })
	return taskID
}

func reassignIssue(t *testing.T, issueID, assigneeType, assigneeID string) {
	t.Helper()
	reassignIssueWith(t, issueID, map[string]any{"assignee_type": assigneeType, "assignee_id": assigneeID})
}

// reassignIssueKeepingRuns reassigns with stop_previous_assignee_runs=false
// (CHE-12534 opt-out). By default a reassignment now stops every unfinished run
// of the previous assignee; the CHE-12369 queued-only boundary tested here is
// what remains when a caller opts out.
func reassignIssueKeepingRuns(t *testing.T, issueID, assigneeType, assigneeID string) {
	t.Helper()
	reassignIssueWith(t, issueID, map[string]any{"assignee_type": assigneeType, "assignee_id": assigneeID, "stop_previous_assignee_runs": false})
}

func reassignIssueWith(t *testing.T, issueID string, body map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	req := newRequest("PUT", "/api/issues/"+issueID, body)
	req = withURLParam(req, "id", issueID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue reassign: expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestUpdateIssueReassignCancelsOnlyQueuedAssignmentRunsOfPreviousAgent(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "ReassignQueuedOld", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "ReassignQueuedNew", []byte("[]"))
	otherAgent := createHandlerTestAgent(t, "ReassignQueuedOther", []byte("[]"))

	issueID := insertAgentAssignedIssue(t, oldAgent, 92120, "reassign-cancel-queued")
	staleQueued := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "assignment")
	oldRunning := insertRunningIssueTask(t, oldAgent, issueID)
	oldComment := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "comment")
	oldWakeup := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "wakeup")
	otherQueued := insertQueuedPriorOwnerTask(t, otherAgent, issueID, "assignment")

	reassignIssueKeepingRuns(t, issueID, "agent", newAgent)

	if got := taskStatus(t, staleQueued); got != "cancelled" {
		t.Fatalf("previous owner's queued assignment run = %q, want cancelled", got)
	}
	if got := taskStatus(t, oldRunning); got != "running" {
		t.Fatalf("previous owner's running writer = %q, want running", got)
	}
	if got := taskStatus(t, oldComment); got != "queued" {
		t.Fatalf("previous owner's comment-triggered run = %q, want queued", got)
	}
	if got := taskStatus(t, oldWakeup); got != "queued" {
		t.Fatalf("previous owner's wakeup run = %q, want queued", got)
	}
	if got := taskStatus(t, otherQueued); got != "queued" {
		t.Fatalf("unrelated agent's queued run = %q, want queued", got)
	}
	if got := queuedTaskCountFor(t, issueID, newAgent); got != 1 {
		t.Fatalf("new owner's queued runs = %d, want exactly 1", got)
	}
	var by string
	if err := testPool.QueryRow(context.Background(), `SELECT COALESCE(cancelled_by_type,'') FROM agent_task_queue WHERE id = $1`, staleQueued).Scan(&by); err != nil {
		t.Fatal(err)
	}
	if by != "system" {
		t.Fatalf("cancelled_by_type = %q, want system", by)
	}
}

func TestUpdateIssueReassignToMemberCancelsPreviousAgentsQueuedRun(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "ReassignQueuedToMember", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, oldAgent, 92121, "reassign-cancel-queued-member")
	stale := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "assignment")

	reassignIssue(t, issueID, "member", testUserID)

	if got := taskStatus(t, stale); got != "cancelled" {
		t.Fatalf("queued run after reassignment to a member = %q, want cancelled", got)
	}
}

func TestUpdateIssueKeepsQueuedRunWhenAssigneeIsUnchanged(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	owner := createHandlerTestAgent(t, "ReassignQueuedSame", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, owner, 92122, "reassign-cancel-queued-same")
	queued := insertQueuedPriorOwnerTask(t, owner, issueID, "assignment")

	reassignIssue(t, issueID, "agent", owner)

	if got := taskStatus(t, queued); got != "queued" {
		t.Fatalf("owner's queued run after a no-op assignment = %q, want queued", got)
	}
}

func TestBatchUpdateIssueReassignCancelsPreviousAgentsQueuedRun(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "BatchReassignQueuedOld", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "BatchReassignQueuedNew", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, oldAgent, 92123, "batch-reassign-cancel-queued")
	stale := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "assignment")
	running := insertRunningIssueTask(t, oldAgent, issueID)

	w := httptest.NewRecorder()
	req := newRequest("POST", "/api/issues/batch-update", map[string]any{
		"issue_ids": []string{issueID},
		"updates":   map[string]any{"assignee_type": "agent", "assignee_id": newAgent, "stop_previous_assignee_runs": false},
	})
	testHandler.BatchUpdateIssues(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("BatchUpdateIssues reassign: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	if got := taskStatus(t, stale); got != "cancelled" {
		t.Fatalf("previous owner's queued run = %q, want cancelled", got)
	}
	if got := taskStatus(t, running); got != "running" {
		t.Fatalf("previous owner's running writer = %q, want running", got)
	}
	if got := queuedTaskCountFor(t, issueID, newAgent); got != 1 {
		t.Fatalf("new owner's queued runs = %d, want exactly 1", got)
	}
}

// The issue is checked as it stands when the cancellation runs: a request that
// captured the old owner and resumes after the issue was handed back keeps the
// old owner's run.
func TestCancelQueuedPriorAssigneeRunsSkipsIssueHandedBack(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "ReassignQueuedHandedBack", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, oldAgent, 92124, "reassign-cancel-queued-back")
	queued := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "assignment")

	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	// The issue is assigned to oldAgent now, as if it had been handed back.
	testHandler.TaskService.CancelQueuedPriorAssigneeRuns(context.Background(), issue, "agent", parseUUID(oldAgent))
	if got := taskStatus(t, queued); got != "queued" {
		t.Fatalf("run of an agent the issue went back to = %q, want queued", got)
	}

	// Through the statement itself: its own guard holds the run.
	cancelled, err := testHandler.Queries.CancelQueuedPriorAssigneeTasks(context.Background(), db.CancelQueuedPriorAssigneeTasksParams{IssueID: parseUUID(issueID), AgentID: parseUUID(oldAgent)})
	if err != nil {
		t.Fatal(err)
	}
	if len(cancelled) != 0 {
		t.Fatalf("statement cancelled %d runs of the current owner", len(cancelled))
	}
}

// A queued assignment run that absorbed a person's comment (CHE-11109) carries
// the only copy of that mention: the prior-owner cancel must not drop it.
func TestCancelQueuedPriorAssigneeRunsKeepsRunThatAbsorbedAComment(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "ReassignQueuedAbsorbedOld", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "ReassignQueuedAbsorbedNew", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, oldAgent, 92125, "reassign-cancel-queued-absorbed")
	// One pending assignment run per (issue, agent): the absorbing run is the only one.
	absorbing := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "assignment")

	var commentID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type)
		VALUES ($1, $2, 'member', $3, 'only copy of this mention', 'comment') RETURNING id
	`, issueID, testWorkspaceID, testUserID).Scan(&commentID); err != nil {
		t.Fatalf("insert comment: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM comment WHERE id = $1`, commentID) })
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET coalesced_comment_ids = ARRAY[$2::uuid] WHERE id = $1`, absorbing, commentID); err != nil {
		t.Fatalf("seed absorbed comment: %v", err)
	}

	reassignIssueKeepingRuns(t, issueID, "agent", newAgent)

	if got := taskStatus(t, absorbing); got != "queued" {
		t.Fatalf("run that absorbed a comment = %q, want queued", got)
	}
}

// Only a status move from inside the previous owner's own run on this issue is
// exempt: the completion settlement (CHE-11873) handles those duplicates. A run
// on another issue settles only that issue, and a reassignment without a status
// change is plain reassignment, so the previous owner's queued duplicate is stale.
func TestIsOwnStepHandoffNeedsAStatusMoveFromTheOwnersRunOnThisIssue(t *testing.T) {
	owner := parseUUID("11111111-1111-4111-8111-111111111111")
	prev := db.Issue{AssigneeType: pgtype.Text{String: "agent", Valid: true}, AssigneeID: owner}
	ownRun := &db.AgentTaskQueue{AgentID: owner}
	otherRun := &db.AgentTaskQueue{AgentID: parseUUID("22222222-2222-4222-8222-222222222222")}
	memberPrev := db.Issue{AssigneeType: pgtype.Text{String: "member", Valid: true}, AssigneeID: owner}
	for _, tc := range []struct {
		name          string
		run           *db.AgentTaskQueue
		prev          db.Issue
		statusChanged bool
		want          bool
	}{
		{"previous agent moves the step from its run on this issue", ownRun, prev, true, true},
		{"previous agent reassigns without a status change", ownRun, prev, false, false},
		{"no run on this issue (a run on another issue, or a member)", nil, prev, true, false},
		{"another agent's run moves the step", otherRun, prev, true, false},
		{"previous owner was a member", ownRun, memberPrev, true, false},
	} {
		if got := isOwnStepHandoff(tc.run, tc.prev, tc.statusChanged); got != tc.want {
			t.Errorf("%s: isOwnStepHandoff = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The previous agent reassigns the issue from inside its own run without a
// status change: its queued same-step duplicate goes, its running run stays.
func TestAgentReassignWithoutStatusChangeCancelsItsOwnQueuedDuplicate(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "ReassignOwnDupOld", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "ReassignOwnDupNew", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, oldAgent, 92126, "reassign-own-duplicate")
	running := insertRunningIssueTask(t, oldAgent, issueID)
	duplicate := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "assignment")

	agentUpdateIssue(t, issueID, oldAgent, running, map[string]any{"assignee_type": "agent", "assignee_id": newAgent}).Want(http.StatusOK)

	if got := taskStatus(t, duplicate); got != "cancelled" {
		t.Fatalf("previous owner's queued duplicate = %q, want cancelled", got)
	}
	if got := taskStatus(t, running); got != "running" {
		t.Fatalf("previous owner's running run = %q, want running", got)
	}
}

// The in-transaction path used by the workflow-edge move and RouteIssue: the
// cancellation commits with the caller's transaction and only cancels the prior
// owner's queued assignment run; a rollback leaves everything queued.
func TestCancelQueuedPriorAssigneeRunsInTxCommitAndRollback(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "ReassignInTxOld", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "ReassignInTxNew", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, oldAgent, 92127, "reassign-in-tx")
	stale := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "assignment")
	comment := insertQueuedPriorOwnerTask(t, oldAgent, issueID, "comment")
	newOwnerQueued := insertQueuedPriorOwnerTask(t, newAgent, issueID, "assignment")
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET assignee_id = $2 WHERE id = $1`, issueID, newAgent); err != nil {
		t.Fatal(err)
	}
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}

	run := func(commit bool) {
		t.Helper()
		tx, err := testPool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		after, err := testHandler.TaskService.CancelQueuedPriorAssigneeRunsInTx(context.Background(), testHandler.Queries.WithTx(tx), issue, "agent", parseUUID(oldAgent))
		if err != nil {
			t.Fatalf("CancelQueuedPriorAssigneeRunsInTx: %v", err)
		}
		if !commit {
			return
		}
		if err := tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if after != nil {
			after()
		}
	}

	run(false)
	if got := taskStatus(t, stale); got != "queued" {
		t.Fatalf("after rollback the prior owner's queued run = %q, want queued", got)
	}

	run(true)
	if got := taskStatus(t, stale); got != "cancelled" {
		t.Fatalf("after commit the prior owner's queued run = %q, want cancelled", got)
	}
	if got := taskStatus(t, comment); got != "queued" {
		t.Fatalf("comment-triggered run = %q, want queued", got)
	}
	if got := taskStatus(t, newOwnerQueued); got != "queued" {
		t.Fatalf("new owner's run = %q, want queued", got)
	}
}

// The CHE-12142 reassignment cleanup also cancels a queued issue_assignment run;
// one that absorbed a mention keeps it (CHE-12369), while a plain one still goes.
func TestReassignKeepsAssignmentRunThatAbsorbedAMention(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	oldAgent := createHandlerTestAgent(t, "ReassignAbsorbedMentionOld", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "ReassignAbsorbedMentionNew", []byte("[]"))
	issueID := insertAgentAssignedIssue(t, oldAgent, 92128, "reassign-absorbed-mention")
	absorbing := insertQueuedIssueTask(t, oldAgent, issueID, "issue_assignment", "")
	var commentID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type)
		VALUES ($1, $2, 'member', $3, 'mention to keep', 'comment') RETURNING id
	`, issueID, testWorkspaceID, testUserID).Scan(&commentID); err != nil {
		t.Fatalf("insert comment: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM comment WHERE id = $1`, commentID) })
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET coalesced_comment_ids = ARRAY[$2::uuid] WHERE id = $1`, absorbing, commentID); err != nil {
		t.Fatalf("seed absorbed mention: %v", err)
	}

	reassignIssueKeepingRuns(t, issueID, "agent", newAgent)

	if got := taskStatus(t, absorbing); got != "queued" {
		t.Fatalf("assignment run that absorbed a mention = %q, want queued", got)
	}
}

// An owner running on issue A who hands off issue B with a status change is not
// finishing B's step: completing A settles only A, so B's queued handoff run of
// the previous owner is stale and goes (CHE-12369). Both writers.
func TestUpdateIssueFromARunOnAnotherIssueCancelsPreviousOwnersQueuedHandoff(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	owner := createHandlerTestAgent(t, "ReassignOtherIssueOwner", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "ReassignOtherIssueNew", []byte("[]"))
	issueA := insertAgentAssignedIssue(t, owner, 92129, "reassign-other-issue-a")
	issueB := insertAgentAssignedIssue(t, owner, 92130, "reassign-other-issue-b")
	runningOnA := insertRunningIssueTask(t, owner, issueA)
	stale := insertQueuedPriorOwnerTask(t, owner, issueB, "assignment")

	agentUpdateIssue(t, issueB, owner, runningOnA, map[string]any{"status": "in_review", "assignee_type": "agent", "assignee_id": newAgent}).Want(http.StatusOK)

	if got := taskStatus(t, stale); got != "cancelled" {
		t.Fatalf("previous owner's queued handoff on the other issue = %q, want cancelled", got)
	}
	if got := taskStatus(t, runningOnA); got != "running" {
		t.Fatalf("owner's running run on its own issue = %q, want running", got)
	}
}

func TestBatchUpdateIssuesFromARunOnAnotherIssueCancelsPreviousOwnersQueuedHandoff(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	owner := createHandlerTestAgent(t, "BatchReassignOtherIssueOwner", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "BatchReassignOtherIssueNew", []byte("[]"))
	issueA := insertAgentAssignedIssue(t, owner, 92131, "batch-reassign-other-issue-a")
	issueB := insertAgentAssignedIssue(t, owner, 92132, "batch-reassign-other-issue-b")
	runningOnA := insertRunningIssueTask(t, owner, issueA)
	stale := insertQueuedPriorOwnerTask(t, owner, issueB, "assignment")

	req := newRequest("POST", "/api/issues/batch-update", map[string]any{
		"issue_ids": []string{issueB},
		"updates":   map[string]any{"status": "in_review", "assignee_type": "agent", "assignee_id": newAgent},
	})
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", owner)
	req.Header.Set("X-Task-ID", runningOnA)
	w := httptest.NewRecorder()
	testHandler.BatchUpdateIssues(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("BatchUpdateIssues: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	if got := taskStatus(t, stale); got != "cancelled" {
		t.Fatalf("previous owner's queued handoff on the other issue = %q, want cancelled", got)
	}
}
