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
// Otherwise the handoff queues its own run: as a deferred row, as a squad stage
// handoff does, when a claimed run holds the assignment slot, so a run claimed
// for the old step cannot swallow the new one and the promoter releases it once
// the slot frees; as a queued run when the slot is free. reused reports a covering run that was already queued. A handoff a
// newer write overtook admits nothing (ErrDuplicatePendingTask).
func (s *TaskService) createDirectWorkflowHandoffTask(ctx context.Context, issue db.Issue, params db.CreateAgentTaskParams) (task db.AgentTaskQueue, reused bool, err error) {
	if s.TxStarter == nil {
		return db.AgentTaskQueue{}, false, errors.New("workflow handoff requires a transaction")
	}
	var stale []db.AgentTaskQueue
	err = s.runInTx(ctx, func(q *db.Queries) (err error) {
		task, reused, stale, err = s.createDirectWorkflowHandoffTaskInTx(ctx, q, issue, params)
		return err
	})
	if err == nil {
		s.publishStaleStepCancelled(ctx, stale)
	}
	return task, reused, err
}

// createDirectWorkflowHandoffTaskInTx is createDirectWorkflowHandoffTask in the
// caller's transaction, for a handoff whose intent settles with its run. On
// ErrDuplicatePendingTask, task.ID names the run that already covers this write
// when one is known (a replay); it is zero when a newer write overtook it.
func (s *TaskService) createDirectWorkflowHandoffTaskInTx(ctx context.Context, q *db.Queries, issue db.Issue, params db.CreateAgentTaskParams) (task db.AgentTaskQueue, reused bool, stale []db.AgentTaskQueue, err error) {
	step := pgtype.Text{String: issue.Status, Valid: true}
	revision := pgtype.Int8{Int64: issue.Revision, Valid: true}
	if _, err := q.LockIssueRunBudget(ctx, issue.ID); err != nil {
		return db.AgentTaskQueue{}, false, nil, err
	}
	lockedAt, err := q.LockWorkflowSquadHandoff(ctx, issue.ID)
	if err != nil {
		return db.AgentTaskQueue{}, false, nil, err
	}
	covering, err := q.GetWorkflowDirectHandoffTask(ctx, db.GetWorkflowDirectHandoffTaskParams{
		IssueID: issue.ID, AgentID: params.AgentID, IssueRevision: issue.Revision,
	})
	if err == nil {
		return db.AgentTaskQueue{ID: covering}, false, nil, ErrDuplicatePendingTask
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return db.AgentTaskQueue{}, false, nil, err
	}
	// A newer write moved the issue on or gave it away before this one
	// got the lock; that write decided the issue's run, so this step,
	// which the issue already left, gets none.
	current, err := q.GetIssue(ctx, issue.ID)
	if err != nil {
		return db.AgentTaskQueue{}, false, nil, err
	}
	if current.Status != issue.Status || current.AssigneeType != issue.AssigneeType || current.AssigneeID != issue.AssigneeID {
		return db.AgentTaskQueue{}, false, nil, ErrDuplicatePendingTask
	}
	rebound, err := q.RebindUnclaimedAssignmentTasks(ctx, db.RebindUnclaimedAssignmentTasksParams{
		WorkflowStep:            step,
		WorkflowHandoffRevision: revision,
		IssueID:                 issue.ID,
		AgentID:                 params.AgentID,
	})
	if err != nil {
		return db.AgentTaskQueue{}, false, nil, err
	}
	for _, t := range rebound {
		if coversHandoff(t, params.HeadSha, lockedAt) {
			return t, true, nil, nil
		}
	}
	// A run parked behind channel media at a step the issue has left holds the
	// pending-run slot without having started, and no rebind takes it: replace
	// it with the run for this step. A claimed run stays and the step queues
	// behind it.
	stale, err = cancelStalePendingStepRunsInTx(ctx, q, issue, params.AgentID, true)
	if err != nil {
		return db.AgentTaskQueue{}, false, nil, err
	}
	// A claimed run still holds the assignment slot: the step waits behind it as
	// a deferred run the promoter releases. With the slot free the step's run
	// is queued at once, so queued comment runs fold into it (CHE-11109).
	if _, err := q.PendingAssignmentTaskForAgent(ctx, db.PendingAssignmentTaskForAgentParams{IssueID: issue.ID, AgentID: params.AgentID}); err == nil {
		params.FireAt = lockedAt
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return db.AgentTaskQueue{}, false, nil, err
	}
	params.WorkflowStep = step
	params.WorkflowHandoffRevision = revision
	// The locked run gate, budget debit, taint and provider hold run here,
	// like every other enqueue; a bare CreateAgentTask skips all four. The
	// blocker release is acknowledged in the same call.
	task, err = s.TxScoped(q).enqueuePreparedInTx(ctx, q, issue, params, OriginDerived, "workflow handoff")
	return task, false, stale, err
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
