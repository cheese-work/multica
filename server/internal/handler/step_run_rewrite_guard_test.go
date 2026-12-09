package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-9605 (S1a): a queued step run (an assignment-level run, or a status
// handoff run) is never rewritten into a comment run by a side-comment merge.
// Every case claims the run through the daemon claim handler and renders the
// prompt the agent would get.

// stepRunFixture is an agent with room for several concurrent claims.
func newStepRunFixture(t *testing.T, name string) issueFoldFixture {
	t.Helper()
	fx := newIssueFoldFixture(t, name)
	dbfx.Exec(t, "UPDATE agent SET max_concurrent_tasks = 8 WHERE id = $1", fx.agentID)
	dbfx.Exec(t, "UPDATE issue SET status = 'agent_review' WHERE id = $1", fx.issueID)
	fx.issue.Status = "agent_review"
	return fx
}

// seedAssignmentStepRun queues an assignment-level step run: no trigger, no wakeup.
func (fx issueFoldFixture) seedAssignmentStepRun(t *testing.T) string {
	t.Helper()
	return dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": fx.runtime, "issue_id": fx.issueID, "status": "queued", "workflow_step": "agent_review"})
}

// seedStatusHandoffStepRun queues a status handoff step run that carries the
// handoff comment as its trigger.
func (fx issueFoldFixture) seedStatusHandoffStepRun(t *testing.T, handoffCommentID, note string) string {
	t.Helper()
	return dbfx.Task(t, fx.agentID, testutil.Cols{
		"runtime_id": fx.runtime, "issue_id": fx.issueID, "status": "queued",
		"trigger_comment_id": handoffCommentID, "trigger_kind": "status_handoff",
		"handoff_note": note, "workflow_step": "agent_review",
	})
}

func (fx issueFoldFixture) task(t *testing.T, taskID string) db.AgentTaskQueue {
	t.Helper()
	task, err := testHandler.Queries.GetAgentTask(context.Background(), parseUUID(taskID))
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// claimNext claims the next queued run of the runtime through the daemon claim
// handler; nil when nothing is claimable.
func claimNext(t *testing.T, runtimeID string) *daemon.Task {
	t.Helper()
	request := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil), "runtimeId", runtimeID)
	var response struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, request).Want(http.StatusOK).JSON(&response)
	if response.Task == nil {
		return nil
	}
	raw, err := json.Marshal(response.Task)
	if err != nil {
		t.Fatal(err)
	}
	var task daemon.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		t.Fatal(err)
	}
	return &task
}

// claimAllOn claims every queued run of the runtime in order, completing each so
// the next can start, and returns the claimed daemon tasks by task id.
func claimAllOn(t *testing.T, runtimeID string) map[string]daemon.Task {
	t.Helper()
	claimed := map[string]daemon.Task{}
	for range 8 {
		task := claimNext(t, runtimeID)
		if task == nil {
			break
		}
		claimed[task.ID] = *task
		// The claim lets one run per (issue, agent) execute at a time.
		dbfx.Exec(t, "UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1", task.ID)
	}
	return claimed
}

func (fx issueFoldFixture) claimAll(t *testing.T) map[string]daemon.Task {
	t.Helper()
	return claimAllOn(t, fx.runtime)
}

// wantStepPrompt fails unless the claimed run renders the step prompt, not a comment prompt.
func wantStepPrompt(t *testing.T, task daemon.Task) {
	t.Helper()
	prompt := daemon.BuildPrompt(task, "codex")
	if !strings.Contains(prompt, "Read the issue with `multica issue get "+task.IssueID) || (task.TriggerCommentID != "" && task.TriggerKind != "status_handoff" && strings.Contains(prompt, "--parent "+task.TriggerCommentID)) {
		t.Fatalf("claimed step run does not render the step prompt:\n%s", prompt)
	}
	if task.TriggerCommentID != "" && task.TriggerKind != "status_handoff" {
		t.Fatalf("step run claimed with comment trigger %s and kind %q", task.TriggerCommentID, task.TriggerKind)
	}
}

// A comment in another thread while an assignment step run is queued coalesces
// into the step run's coalesced_comment_ids (CHE-11109) without rewriting the
// step run's trigger, prompt, or attribution (CHE-9605).
func TestCrossThreadCommentKeepsQueuedAssignmentStepRun(t *testing.T) {
	fx := newStepRunFixture(t, "step cross thread")
	stepID := fx.seedAssignmentStepRun(t)
	root := dbfx.Comment(t, fx.issueID, "side question")

	if got := fx.enqueue(t, root, commentAgentTrigger{Source: commentTriggerSourceMentionAgent, AlreadyPending: true}); got != DispatchCoalesced {
		t.Fatalf("comment: got %s, want coalesced into the queued step run", got)
	}
	if queued := fx.tasks(t, "queued"); len(queued) != 1 {
		t.Fatalf("got %d queued runs, want 1 coalesced step run", len(queued))
	}
	step := fx.task(t, stepID)
	if step.TriggerCommentID.Valid || !slices.Contains(coalescedIDs(step), root) {
		t.Fatalf("step run trigger=%v coalesced=%v, want NULL trigger and coalesced [%s]", step.TriggerCommentID, coalescedIDs(step), root)
	}
	claimed := claimNextWithCaps(t, fx.runtime, "coalesced-comments-v1,step-coalesced-comments-v1")
	if claimed == nil || claimed.ID != stepID {
		t.Fatalf("claimed = %+v, want step run %s", claimed, stepID)
	}
	wantStepPrompt(t, *claimed)
	if prompt := daemon.BuildPrompt(*claimed, "codex"); !strings.Contains(prompt, "side question") || !strings.Contains(prompt, "--parent "+root) {
		t.Fatalf("coalesced step prompt missing side comment:\n%s", prompt)
	}
	if delivered := uuidsToStrings(fx.task(t, stepID).DeliveredCommentIds); !slices.Contains(delivered, root) {
		t.Fatalf("delivered_comment_ids = %v, want %s", delivered, root)
	}
}

// Same, for a status handoff step run in the handoff comment's thread.
func TestCrossThreadCommentKeepsQueuedStatusHandoffStepRun(t *testing.T) {
	fx := newStepRunFixture(t, "step cross thread handoff")
	handoff := dbfx.Comment(t, fx.issueID, "review this please")
	stepID := fx.seedStatusHandoffStepRun(t, handoff, "")
	other := dbfx.Comment(t, fx.issueID, "decision answer")

	if got := fx.enqueue(t, other, commentAgentTrigger{Source: commentTriggerSourceMentionAgent, AlreadyPending: true}); got != DispatchCoalesced {
		t.Fatalf("comment: got %s, want coalesced into the queued status handoff run", got)
	}
	if queued := fx.tasks(t, "queued"); len(queued) != 1 {
		t.Fatalf("got %d queued runs, want 1 coalesced status handoff run", len(queued))
	}
	step := fx.task(t, stepID)
	if uuidToString(step.TriggerCommentID) != handoff || step.TriggerKind.String != "status_handoff" || !slices.Contains(coalescedIDs(step), other) {
		t.Fatalf("status handoff run trigger=%s kind=%q coalesced=%v, want handoff=%s and coalesced [%s]",
			uuidToString(step.TriggerCommentID), step.TriggerKind.String, coalescedIDs(step), handoff, other)
	}
	// Legacy daemon without step-coalesced-comments-v1 keeps step prompt free of
	// the coalesced comment and does not receipt it.
	claimed := fx.claimAll(t)
	got, ok := claimed[stepID]
	if !ok || got.TriggerKind != "status_handoff" || got.TriggerCommentID != handoff {
		t.Fatalf("claimed step run = %+v", got)
	}
	if prompt := daemon.BuildPrompt(got, "codex"); strings.Contains(prompt, other) {
		t.Fatalf("legacy step prompt answers the side comment:\n%s", prompt)
	}
}

// A comment in the handoff thread while the status handoff step run is queued
// keeps the step run's trigger/kind/note intact (CHE-9605), records the reply
// in coalesced_comment_ids (CHE-11109), and is replayed after a legacy claim.
func TestSameThreadCommentKeepsQueuedStatusHandoffStepRun(t *testing.T) {
	fx := newStepRunFixture(t, "step same thread")
	handoff := dbfx.Comment(t, fx.issueID, "review this please")
	stepID := fx.seedStatusHandoffStepRun(t, handoff, "scope: only the login flow")
	reply := dbfx.Comment(t, fx.issueID, "one more thing", testutil.Cols{"parent_id": handoff})

	got := fx.enqueue(t, reply, commentAgentTrigger{Source: commentTriggerSourceMentionAgent, AlreadyPending: true})
	if got != DispatchCoalesced {
		t.Fatalf("same-thread comment: got %s, want coalesced into the step run", got)
	}
	step := fx.task(t, stepID)
	if uuidToString(step.TriggerCommentID) != handoff || step.TriggerKind.String != "status_handoff" || step.HandoffNote.String != "scope: only the login flow" {
		t.Fatalf("status handoff run was rewritten: trigger=%s kind=%q note=%q", uuidToString(step.TriggerCommentID), step.TriggerKind.String, step.HandoffNote.String)
	}
	if !slices.Contains(coalescedIDs(step), reply) {
		t.Fatalf("step run coalesced_comment_ids = %v, want %s", coalescedIDs(step), reply)
	}
	claimed := fx.claimAll(t)
	if got := claimed[stepID]; got.TriggerKind != "status_handoff" || got.HandoffNote != "scope: only the login flow" {
		t.Fatalf("claimed step run lost its handoff: %+v", got)
	}
	// On a legacy claim (no step-coalesced-comments-v1), the reply stays
	// undelivered so completion replay queues a follow-up run for it.
	var delivered []string
	row := fx.task(t, stepID)
	delivered = uuidsToStrings(row.DeliveredCommentIds)
	if slices.Contains(delivered, reply) {
		t.Fatalf("reply was recorded as delivered by the legacy step claim: %v", delivered)
	}
	// After the run completes, the replay queues a follow-up run for the reply.
	completed := fx.task(t, stepID)
	testHandler.reconcileCommentsOnCompletion(context.Background(), &completed)
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued' AND (trigger_comment_id = $3 OR $3 = ANY(coalesced_comment_ids))`, fx.issueID, fx.agentID, reply); n != 1 {
		t.Fatalf("got %d follow-up runs for the reply after the step run, want 1", n)
	}
}

// The post-insert sibling collapse folds a fresh comment run into an existing
// queued step run without rewriting the step run's trigger or attribution.
func TestSiblingCollapseSkipsQueuedStepRun(t *testing.T) {
	fx := newStepRunFixture(t, "step collapse")
	stepID := fx.seedAssignmentStepRun(t)
	root := dbfx.Comment(t, fx.issueID, "side question")
	commentID := dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": fx.runtime, "issue_id": fx.issueID, "status": "queued", "trigger_comment_id": root})
	comment := fx.task(t, commentID)

	if !testHandler.collapseIntoQueuedSibling(context.Background(), fx.issue, comment) {
		t.Fatal("expected duplicate comment run to collapse into the queued step run")
	}
	if got := fx.task(t, commentID); got.Status != "cancelled" {
		t.Fatalf("comment run status = %s, want cancelled", got.Status)
	}
	if step := fx.task(t, stepID); step.TriggerCommentID.Valid || !slices.Contains(coalescedIDs(step), root) {
		t.Fatalf("step run trigger=%v coalesced=%v, want NULL trigger and coalesced [%s]", step.TriggerCommentID, coalescedIDs(step), root)
	}
}

// A squad leader's step run absorbs leader comments without losing its step identity.
func TestCrossThreadCommentKeepsQueuedLeaderStepRun(t *testing.T) {
	fx := newStepRunFixture(t, "step leader")
	squadID := dbfx.Squad(t, "step leader squad", fx.agentID)
	t.Cleanup(func() { dbfx.Exec(t, "DELETE FROM squad WHERE id = $1", squadID) })
	squad, err := testHandler.Queries.GetSquad(context.Background(), parseUUID(squadID))
	if err != nil {
		t.Fatal(err)
	}
	stepID := dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": fx.runtime, "issue_id": fx.issueID, "status": "queued", "is_leader_task": true, "squad_id": squadID, "workflow_step": "agent_review"})
	root := dbfx.Comment(t, fx.issueID, "decision answer")

	got := fx.enqueue(t, root, commentAgentTrigger{Source: commentTriggerSourceMentionSquadLeader, Squad: &squad, AlreadyPending: true})
	if got != DispatchCoalesced {
		t.Fatalf("leader comment: got %s, want coalesced into the leader step run", got)
	}
	if step := fx.task(t, stepID); step.TriggerCommentID.Valid || !slices.Contains(coalescedIDs(step), root) {
		t.Fatalf("leader step run trigger=%s coalesced=%v, want NULL trigger and coalesced [%s]", uuidToString(step.TriggerCommentID), coalescedIDs(step), root)
	}
}

// A decision answer gets its own comment run when the recipient's only queued
// run is a step run; a running step run still takes planned input.
func TestDecisionRecipientSkipsQueuedStepRun(t *testing.T) {
	fx := newStepRunFixture(t, "step decision")
	stepID := fx.seedAssignmentStepRun(t)
	snapshot := &decisionWakeSnapshot{issue: fx.issue}
	if err := testHandler.loadDecisionRecipient(context.Background(), testHandler.Queries, snapshot, fx.issue.AssigneeID); err != nil {
		t.Fatal(err)
	}
	if snapshot.task.ID.Valid {
		t.Fatalf("decision recipient picked queued step run %s", uuidToString(snapshot.task.ID))
	}

	dbfx.Exec(t, "UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1", stepID)
	snapshot = &decisionWakeSnapshot{issue: fx.issue}
	if err := testHandler.loadDecisionRecipient(context.Background(), testHandler.Queries, snapshot, fx.issue.AssigneeID); err != nil {
		t.Fatal(err)
	}
	if uuidToString(snapshot.task.ID) != stepID {
		t.Fatalf("decision recipient = %s, want the running step run %s", uuidToString(snapshot.task.ID), stepID)
	}
}

// Entering a step is covered only by a step run for that step; a comment run
// does not stand in for it.
func TestPendingStepCountIgnoresCommentRuns(t *testing.T) {
	fx := newStepRunFixture(t, "step count")
	root := dbfx.Comment(t, fx.issueID, "side question")
	dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": fx.runtime, "issue_id": fx.issueID, "status": "queued", "trigger_comment_id": root})
	params := db.HasPendingTaskForIssueAndAgentAtStepParams{IssueID: fx.issue.ID, AgentID: fx.agent.ID, Step: "agent_review"}

	has, err := testHandler.Queries.HasPendingTaskForIssueAndAgentAtStep(context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatal("a comment run was counted as the run for the entered step")
	}
	fx.seedAssignmentStepRun(t)
	has, err = testHandler.Queries.HasPendingTaskForIssueAndAgentAtStep(context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	if !has {
		t.Fatal("the step run was not counted")
	}
}

// The budget-resume fold keeps a queued step run and holds the refusal.
func TestResumeSurvivorKeepsQueuedStepRun(t *testing.T) {
	fx := newStepRunFixture(t, "step resume")
	stepID := fx.seedAssignmentStepRun(t)
	root := dbfx.Comment(t, fx.issueID, "refused comment")
	refusal := db.RunBudgetRefusal{TriggerCommentID: parseUUID(root), AgentID: fx.agent.ID, Trigger: "mention"}
	prep := testHandler.prepareBind(context.Background(), refusal, fx.issue)
	if prep == nil {
		t.Fatal("no bind prep for the stored comment")
	}
	var held error
	err := testHandler.underIssueLock(context.Background(), fx.issue.ID, func(q *db.Queries) error {
		_, held = testHandler.bindSurvivor(context.Background(), q, refusal, parseUUID(stepID), prep)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(held, errResumeSurvivorHeld) {
		t.Fatalf("bindSurvivor = %v, want errResumeSurvivorHeld", held)
	}
	if step := fx.task(t, stepID); step.TriggerCommentID.Valid || len(step.CoalescedCommentIds) != 0 {
		t.Fatalf("step run was rewritten: trigger=%v coalesced=%v", step.TriggerCommentID, coalescedIDs(step))
	}
}

var _ = pgtype.UUID{}
