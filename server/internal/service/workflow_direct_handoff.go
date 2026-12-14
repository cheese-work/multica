package service

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// createDirectWorkflowHandoffTask admits a workflow handoff to an agent
// assignee (MUL-10597). The agent's runs on the issue that no daemon has
// claimed yet move to the entered step, and one of them covers the handoff.
// Otherwise the handoff queues its own run as a deferred row, as a squad stage
// handoff does: it waits for the assignment slot, so a run claimed for the old
// step cannot swallow the new one, and the promoter releases it once the slot
// frees. reused reports a covering run that was already queued. A handoff a
// newer write overtook admits nothing (ErrDuplicatePendingTask).
func (s *TaskService) createDirectWorkflowHandoffTask(ctx context.Context, issue db.Issue, params db.CreateAgentTaskParams) (task db.AgentTaskQueue, reused bool, err error) {
	if s.TxStarter == nil {
		return db.AgentTaskQueue{}, false, errors.New("workflow handoff requires a transaction")
	}
	step := pgtype.Text{String: issue.Status, Valid: true}
	revision := pgtype.Int8{Int64: issue.Revision, Valid: true}
	err = s.runInTx(ctx, func(q *db.Queries) error {
		if _, err := q.LockIssueRunBudget(ctx, issue.ID); err != nil {
			return err
		}
		lockedAt, err := q.LockWorkflowSquadHandoff(ctx, issue.ID)
		if err != nil {
			return err
		}
		_, err = q.GetWorkflowDirectHandoffTask(ctx, db.GetWorkflowDirectHandoffTaskParams{
			IssueID: issue.ID, AgentID: params.AgentID, IssueRevision: issue.Revision,
		})
		if err == nil {
			return ErrDuplicatePendingTask
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// A newer write moved the issue on or gave it away before this one
		// got the lock; that write decided the issue's run, so this step,
		// which the issue already left, gets none.
		current, err := q.GetIssue(ctx, issue.ID)
		if err != nil {
			return err
		}
		if current.Status != issue.Status || current.AssigneeType != issue.AssigneeType || current.AssigneeID != issue.AssigneeID {
			return ErrDuplicatePendingTask
		}
		rebound, err := q.RebindUnclaimedAssignmentTasks(ctx, db.RebindUnclaimedAssignmentTasksParams{
			WorkflowStep:            step,
			WorkflowHandoffRevision: revision,
			IssueID:                 issue.ID,
			AgentID:                 params.AgentID,
		})
		if err != nil {
			return err
		}
		for _, t := range rebound {
			if coversHandoff(t, params.HeadSha, lockedAt) {
				task, reused = t, true
				return nil
			}
		}
		params.FireAt = lockedAt
		params.WorkflowStep = step
		params.WorkflowHandoffRevision = revision
		// The locked run gate, budget debit, taint and provider hold run here,
		// like every other enqueue; a bare CreateAgentTask skips all four. The
		// blocker release is acknowledged in the same call.
		task, err = s.TxScoped(q).enqueuePreparedInTx(ctx, q, issue, params, OriginDerived, "workflow handoff")
		return err
	})
	return task, reused, err
}

// coversHandoff reports whether an unclaimed run can stand in for a new
// handoff run: it is due now (a deferred retry waiting out a backoff is not)
// and it targets the same reviewed head (TEN-356).
func coversHandoff(t db.AgentTaskQueue, headSha pgtype.Text, now pgtype.Timestamptz) bool {
	if t.Status == "deferred" && (!t.FireAt.Valid || !now.Valid || t.FireAt.Time.After(now.Time)) {
		return false
	}
	if !headSha.Valid || headSha.String == "" {
		return true
	}
	var stamp struct {
		HeadSha string `json:"head_sha"`
	}
	return len(t.Context) > 0 && json.Unmarshal(t.Context, &stamp) == nil && stamp.HeadSha == headSha.String
}
