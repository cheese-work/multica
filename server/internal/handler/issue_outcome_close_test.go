package handler

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12607: the done step's outcome_measured gate holds for every system path
// into done. An auto-close waits without a run, an edge move is refused, and a
// comment with the Deployed, Applied and Measured lines closes the issue.

const outcomeEvidence = "Deployed: abcdef1 on the live host\nApplied: outcome_measured=block\nMeasured: 6 runs per done, source: https://example.test/q"

var outcomeDoneStep = map[string]any{"status_key": "done", "entry": []map[string]any{gate("outcome_measured", "block")}}

// withOutcomeGate saves steps with their done step replaced by the gated one.
func withOutcomeGate(steps []map[string]any) []map[string]any {
	out := slices.Clone(steps)
	for i, s := range out {
		if s["status_key"] == "done" {
			out[i] = outcomeDoneStep
		}
	}
	return out
}

func (c autoClose) memberComment(t *testing.T, content string) {
	t.Helper()
	req := withURLParam(newRequest(http.MethodPost, "/api/issues/"+c.issueID+"/comments", map[string]any{"content": content}), "id", c.issueID)
	testutil.Call(t, testHandler.CreateComment, req).Want(http.StatusCreated)
}

// wantStillWaiting: the issue stays on its step with one wait row and no
// auto_closed row. It counts no runs: a member's comment on an issue assigned
// to an agent starts the normal comment run, which this mechanism does not own.
func (c autoClose) wantStillWaiting(t *testing.T, step string) {
	t.Helper()
	if status, _, _ := issueStatusAndAssignee(t, c.issueID); status != step {
		t.Fatalf("status = %q, want %s", status, step)
	}
	if n := c.activities(t, "auto_close_pending_outcome"); n != 1 {
		t.Fatalf("auto_close_pending_outcome rows = %d, want 1", n)
	}
	if n := c.activities(t, "auto_closed"); n != 0 {
		t.Fatalf("auto_closed rows = %d, want 0", n)
	}
}

// wantWaitingForOutcome is wantStillWaiting for the entry move itself, which
// starts no run at all.
func (c autoClose) wantWaitingForOutcome(t *testing.T, step string) {
	t.Helper()
	c.wantStillWaiting(t, step)
	if n := c.acceptorRuns(t); n != 0 {
		t.Fatalf("acceptor runs = %d, want 0 while the evidence is missing", n)
	}
}

// wantClosedByEvidence: the evidence comment closed the issue through the
// auto-close path (one auto_closed row), not through a handler run.
func (c autoClose) wantClosedByEvidence(t *testing.T) {
	t.Helper()
	if status, _, _ := issueStatusAndAssignee(t, c.issueID); status != "done" {
		t.Fatalf("status = %q, want done", status)
	}
	if n := c.activities(t, "auto_closed"); n != 1 {
		t.Fatalf("auto_closed rows = %d, want 1", n)
	}
}

// A clean child enters merged with no evidence: no close and no run. Only a
// comment since the merge that carries the three lines closes it.
func TestOutcomeClose_MergedEntryWaitsWithoutARunThenClosesOnEvidence(t *testing.T) {
	c := newAutoCloseMerged(t, "block")
	wf := createTestWorkflowSteps(t, "Outcome merged "+workflowTestSuffix(), withOutcomeGate(autoCloseMergedSteps))
	setProjectWorkflow(t, c.projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	setColumnHandoff(t, c.projectID, "merged", handToAgent(c.acceptor, "Close it.")).Want(http.StatusOK)
	c.seedVerdict(t, "review_passed", "[]", autoCloseHead, "1 hour")
	c.mergedPR(t, autoCloseHead, "main", "main")
	c.enterMerged(t)
	c.wantWaitingForOutcome(t, "merged")

	c.memberComment(t, "Looks deployed, checking the numbers.")
	c.wantStillWaiting(t, "merged")

	c.memberComment(t, outcomeEvidence)
	c.wantClosedByEvidence(t)
}

// The pr.merged edge to done and the issue's own watcher: the merge arrives,
// the evidence does not, so the watcher moves nothing and starts no run.
func TestOutcomeClose_PRMergedEdgeWaitsThenClosesOnEvidence(t *testing.T) {
	c := newCloseOrDispatch(t, "block", "none")
	wf := createTestWorkflowSteps(t, "Outcome edge "+workflowTestSuffix(), withOutcomeGate(closeOrDispatchSteps))
	setProjectWorkflow(t, c.projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	setColumnHandoff(t, c.projectID, "agent_accepted", handToAgent(c.acceptor, "Accept it.")).Want(http.StatusOK)
	c.seedVerdict(t, "review_passed", "[]", autoCloseHead, "1 hour")
	prID := c.newPR(t, autoCloseHead)
	c.enter(t)
	c.wantPending(t)

	c.mergeNow(t, prID)
	tickEdges(t)
	if status, _, _ := issueStatusAndAssignee(t, c.issueID); status != "agent_accepted" {
		t.Fatalf("status after the merge without evidence = %q, want agent_accepted", status)
	}
	if n := c.acceptorRuns(t); n != 0 {
		t.Fatalf("acceptor runs = %d, want 0", n)
	}
	if n := c.activities(t, "auto_close_pending_outcome"); n != 1 {
		t.Fatalf("auto_close_pending_outcome rows = %d, want 1", n)
	}
	dbfx.Exec(t, `UPDATE issue_wakeup SET next_fire_at = now() WHERE issue_id = $1 AND system_rule = 'workflow_edges'`, c.issueID)
	tickEdges(t)
	if n := c.activities(t, "auto_close_pending_outcome"); n != 1 {
		t.Fatalf("a second look wrote another pending row: %d", n)
	}

	c.memberComment(t, outcomeEvidence)
	c.wantClosedByEvidence(t)
}

// Any system edge move into done meets the gate, with or without a wait row.
func TestOutcomeClose_EdgeMoveIntoDoneIsRefusedUntilEvidence(t *testing.T) {
	c := newAutoCloseMerged(t, "block")
	wf := createTestWorkflowSteps(t, "Outcome move "+workflowTestSuffix(), withOutcomeGate(autoCloseMergedSteps))
	setProjectWorkflow(t, c.projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	dbfx.Exec(t, `UPDATE issue SET status = 'merged' WHERE id = $1`, c.issueID)
	markEntered(t, c.issueID, "merged", "2026-01-02T00:00:00Z")

	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(c.issueID))
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"workflow_edge", "auto_close", "pr_automation"} {
		moved, _, err := testHandler.tryMoveIssueOnEdge(context.Background(), issue, "done", source, nil, true)
		var gateErr *EntryGateError
		if moved || !errors.As(err, &gateErr) {
			t.Fatalf("%s: moved=%v err=%v, want a refused entry", source, moved, err)
		}
	}
	if status, _, _ := issueStatusAndAssignee(t, c.issueID); status != "merged" {
		t.Fatalf("status = %q, want merged", status)
	}
	if n := c.acceptorRuns(t); n != 0 {
		t.Fatalf("acceptor runs = %d, want 0", n)
	}

	// Evidence that is older than the merge does not count.
	addGateComment(t, c.issueID, "member", testUserID, outcomeEvidence, "2026-01-01T00:00:00Z")
	if moved, _, err := testHandler.tryMoveIssueOnEdge(context.Background(), issue, "done", "workflow_edge", nil, false); moved || err == nil {
		t.Fatalf("pre-merge evidence moved the issue: moved=%v err=%v", moved, err)
	}

	addGateComment(t, c.issueID, "member", testUserID, outcomeEvidence, "2026-01-03T00:00:00Z")
	if moved, _, err := testHandler.tryMoveIssueOnEdge(context.Background(), issue, "done", "workflow_edge", nil, false); !moved || err != nil {
		t.Fatalf("with evidence: moved=%v err=%v, want a move", moved, err)
	}
}

// With no merge recorded, full evidence still does not open the gate.
func TestOutcomeClose_EvidenceWithoutAMergeIsRefused(t *testing.T) {
	c := newEdgeCase(t, 12607030, outcomeSteps("block"))
	c.enter(t, "in_progress")
	addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), outcomeEvidence, "2026-01-03T00:00:00Z")
	res := moveIssue(t, c.issueID, "done")
	res.Want(http.StatusConflict)
	if got := failedGuards(t, res); len(got) != 1 || got[0] != "outcome_measured" {
		t.Fatalf("failed guards = %v; body %s", got, res.Text())
	}
}
