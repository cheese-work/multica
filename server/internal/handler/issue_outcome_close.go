package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The done step's outcome_measured gate (CHE-12607) holds for every system
// path into done, not only a person's status write:
//
//   - the edge move itself refuses (guardOutcomeMove, called by
//     moveIssueOnEdgeTxWithRecovery), so a pr.merged, agent_done, CI or merge
//     automation edge cannot close an issue without the evidence;
//   - auto-close on entry to agent_accepted or merged waits without a run
//     (closeOutcomePendingOutcome) and records auto_close_pending_outcome once;
//   - a comment on a waiting issue re-reads the evidence (retryPendingOutcome),
//     so the issue closes the moment the lines are there.

const (
	// failureOutcomeMeasured is the first_failure an outcome wait records.
	failureOutcomeMeasured = issueworkflow.GuardOutcomeMeasured
	// activityAutoClosePendingOutcome marks an issue that waits for evidence.
	activityAutoClosePendingOutcome = "auto_close_pending_outcome"
)

// outcomeRefusal reports why the target step's outcome_measured block gate
// refuses a system move into it, "" when the move may go on. A system move
// skips entry gates, so the gate is read here at full strength: no person is
// present to override. A workflow that cannot be read refuses (fail closed).
func (h *Handler) outcomeRefusal(ctx context.Context, q *db.Queries, issue db.Issue, target string) string {
	f := h.outcomeFailure(ctx, q, issue, target, true)
	if f == nil {
		return ""
	}
	return f.Fact
}

// outcomeFailure is the failed block gate behind outcomeRefusal, nil when the
// move may go on. An unreadable workflow fails the gate only when strict: the
// move transaction reads the same workflow next and refuses on its own.
func (h *Handler) outcomeFailure(ctx context.Context, q *db.Queries, issue db.Issue, target string, strict bool) *issueworkflow.EntryFailure {
	def, _, err := issueworkflow.ForIssue(ctx, q, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil && !errors.Is(err, issueworkflow.ErrOverrideMissing) {
		if !strict {
			return nil
		}
		return &issueworkflow.EntryFailure{Guard: issueworkflow.GuardOutcomeMeasured, Mode: issueworkflow.EntryModeBlock, Fact: "the workflow could not be read: " + err.Error()}
	}
	if def == nil {
		return nil
	}
	step, ok := def.Step(target)
	if !ok || !entryGateBlocks(step, issueworkflow.GuardOutcomeMeasured) {
		return nil
	}
	facts := issueworkflow.Facts{Outcome: loadOutcomeFacts(ctx, q, issue)}
	for _, f := range issueworkflow.EvaluateEntry(step.Entry, facts) {
		if f.Guard == issueworkflow.GuardOutcomeMeasured && f.Mode == issueworkflow.EntryModeBlock {
			return &f
		}
	}
	return nil
}

// outcomeCloseRefusal is outcomeRefusal for the done edge, read for the
// auto-close check.
func (h *Handler) outcomeCloseRefusal(ctx context.Context, issue db.Issue) string {
	return h.outcomeRefusal(ctx, h.Queries, issue, "done")
}

// guardOutcomeMove refuses a system move into a step whose outcome_measured
// block gate fails. The error is an *EntryGateError, so a caller that already
// treats a refused entry as "not moved" keeps the issue where it is and starts
// no run. It runs in the move's transaction, before the write.
func (h *Handler) guardOutcomeMove(ctx context.Context, q *db.Queries, issue db.Issue, to string) error {
	if to == issue.Status {
		return nil
	}
	f := h.outcomeFailure(ctx, q, issue, to, false)
	if f == nil {
		return nil
	}
	return &EntryGateError{Step: to, Failed: []issueworkflow.EntryFailure{*f}}
}

// entryGateBlocks reports whether the step has a block-mode gate of kind.
func entryGateBlocks(step issueworkflow.Step, kind string) bool {
	for _, g := range step.Entry {
		if parsed, err := issueworkflow.ParseGuard(g.Guard); err == nil && parsed.Kind == kind && g.Mode == issueworkflow.EntryModeBlock {
			return true
		}
	}
	return false
}

// recordPendingOutcome leaves the one activity of an outcome wait.
func (h *Handler) recordPendingOutcome(ctx context.Context, issue db.Issue, predicates string) {
	h.recordReviewActivity(ctx, issue.ID, "system", "", activityAutoClosePendingOutcome, map[string]string{
		"predicates": predicates, "first_failure": failureOutcomeMeasured, "refusal": h.outcomeCloseRefusal(ctx, issue),
	})
}

// pendingOutcomeLive reports whether the issue waits for outcome evidence: the
// newest of its pending-outcome, pending-ended and status rows is the wait.
func (h *Handler) pendingOutcomeLive(ctx context.Context, issueID pgtype.UUID) bool {
	rows, err := h.Queries.ListActivitiesForIssue(ctx, db.ListActivitiesForIssueParams{IssueID: issueID, Limit: 200})
	if err != nil {
		return false
	}
	for i := len(rows) - 1; i >= 0; i-- {
		switch rows[i].Action {
		case activityAutoClosePendingOutcome:
			return true
		case activityAutoCloseEnded, activityAutoClosed, "status_changed":
			return false
		}
	}
	return false
}

// retryPendingOutcome runs after a comment is stored. An issue that waits for
// outcome evidence reads the close check again: closed when the evidence is
// there, still waiting when it is not, and the step's handler runs when some
// other predicate broke meanwhile. Any other issue is left alone.
func (h *Handler) retryPendingOutcome(ctx context.Context, issueID pgtype.UUID) {
	issue, err := h.Queries.GetIssue(ctx, issueID)
	if err != nil || !entersAutoCloseStep(issue.Status) || !h.pendingOutcomeLive(ctx, issue.ID) {
		return
	}
	d := h.closeOrDispatch(ctx, issue)
	switch d.Outcome {
	case closeOutcomePendingOutcome, closeOutcomePendingMerge:
		return
	case closeOutcomeClosed:
		if h.closeIssue(ctx, issue, d.Predicates) {
			return
		}
	}
	if !h.dispatchIssueRun(ctx, issue, service.IssueRunTrigger{
		IssueID: issue.ID, AgentID: issue.AssigneeID, AssigneeType: issue.AssigneeType.String,
	}, "system", "", "") {
		slog.Warn("pending outcome: step run not started; the next comment tries again", "issue_id", uuidToString(issue.ID), "outcome", fmt.Sprint(d.Outcome))
		return
	}
	h.recordReviewActivity(ctx, issue.ID, "system", "", activityAutoCloseEnded, map[string]string{"predicates": d.Predicates, "outcome": "dispatch"})
}
