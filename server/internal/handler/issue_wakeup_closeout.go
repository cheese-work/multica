package handler

import (
	"context"
	"log/slog"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// advanceSourceTaskWakeupStep carries non-observer wakeups registered by run
// forward when that same run parks the issue in blocked. A post-merge closeout
// run often arms its condition/time wakeup while the issue is still at merged
// and then transitions merged -> blocked in the same turn; keeping the wakeup
// stamped with merged would cause the wakeup run to wake up step-moved against
// its own park (CHE-11316). External or coordinator moves to blocked have nil
// or a different run ID, so they still trigger workflow_step_moved.
func (h *Handler) advanceSourceTaskWakeupStep(ctx context.Context, run *db.AgentTaskQueue, prev, issue db.Issue) {
	if h.DB == nil || run == nil || !run.ID.Valid || prev.Status == issue.Status || issue.Status != issuestatus.Blocked {
		return
	}
	if _, err := h.DB.Exec(ctx, `
		UPDATE issue_wakeup
		SET workflow_step = $3, updated_at = clock_timestamp()
		WHERE issue_id = $1
		  AND source_task_id = $2
		  AND workflow_step = $4
		  AND COALESCE(purpose, '') != 'observe'
	`, issue.ID, run.ID, issue.Status, prev.Status); err != nil {
		slog.Warn("workflow: advance wakeup step into blocked failed",
			"issue_id", uuidToString(issue.ID), "task_id", uuidToString(run.ID), "error", err)
	}
}

// wakeupOwnsBlockedStep reports whether task is a non-observer wakeup bound to
// blocked that was registered by an earlier run on this issue. Even when the
// blocked column hands off to a separate triage agent, the wakeup run owns
// resolving the blocker its registering run parked for (CHE-11316).
func (h *Handler) wakeupOwnsBlockedStep(ctx context.Context, q *db.Queries, issue db.Issue, task *db.AgentTaskQueue) bool {
	if issue.Status != issuestatus.Blocked || task == nil ||
		task.IssueID != issue.ID ||
		task.TriggerEvidenceKind.String != "issue_wakeup" ||
		!task.DelegatedFromTaskID.Valid ||
		!task.WorkflowStep.Valid || task.WorkflowStep.String != issuestatus.Blocked {
		return false
	}
	if task.TriggerEvidenceRefID.Valid && q != nil {
		w, err := q.GetIssueWakeup(ctx, db.GetIssueWakeupParams{
			ID:          task.TriggerEvidenceRefID,
			WorkspaceID: issue.WorkspaceID,
		})
		if err != nil || w.Purpose.String == "observe" {
			return false
		}
	}
	return true
}

// verifiedPostMergeBlockedCloseout permits a blocked -> done status transition
// from a blocker-owning wakeup run on workflows whose blocked step omits an
// explicit done edge (such as Quick), provided every post-merge closeout
// predicate holds: no delivery stop hold on the issue or parent, all child issues in
// terminal categories, no open decision request, and at least one linked PR
// with every linked PR merged into the repository's default branch.
func (h *Handler) verifiedPostMergeBlockedCloseout(ctx context.Context, q *db.Queries, prev db.Issue, targetStatus string, def issueworkflow.Definition, run *db.AgentTaskQueue) bool {
	if prev.Status != issuestatus.Blocked || targetStatus != issuestatus.Done || !def.Has(issuestatus.Done) {
		return false
	}
	if !h.wakeupOwnsBlockedStep(ctx, q, prev, run) {
		return false
	}
	if hasCheeseStopLine(prev.Description.String) {
		return false
	}
	if prev.ParentIssueID.Valid {
		parent, err := q.GetIssue(ctx, prev.ParentIssueID)
		if err != nil || metadataString(parent.Metadata, deliveryStopKey) == "stopped" {
			return false
		}
	}
	children, err := q.ListChildIssues(ctx, prev.ID)
	if err != nil {
		return false
	}
	for _, c := range children {
		cat := issuestatus.Category(ctx, q, c.WorkspaceID, c.Status)
		if cat != issuestatus.CategoryDone && cat != issuestatus.CategoryClosed {
			return false
		}
	}
	openDecision, err := q.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{
		WorkspaceID: prev.WorkspaceID,
		IssueID:     prev.ID,
	})
	if err != nil || openDecision {
		return false
	}
	prs, err := q.ListIssuePullRequestHeads(ctx, prev.ID)
	if err != nil || len(prs) == 0 {
		return false
	}
	for _, pr := range prs {
		if pr.State != "merged" || pr.BaseRef == "" || pr.BaseRef != pr.DefaultBranch {
			return false
		}
	}
	return true
}
