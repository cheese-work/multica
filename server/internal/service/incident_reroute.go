package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// ErrRerouteNotApplicable: the issue is no longer assigned to the agent that
// failed, or that agent already has an active run on it. Another path (a native
// retry, a person) owns the work now, so the incident loop leaves it alone.
var ErrRerouteNotApplicable = errors.New("incident reroute: the issue is no longer on the affected agent")

// RerouteFailedRunResult is the issue before and after a failed run moved.
type RerouteFailedRunResult struct {
	Prev    db.Issue
	Updated db.Issue
	Task    db.AgentTaskQueue
}

// incidentRetryStillValidFor reads, in the caller's transaction, whether the failed run is still the work an
// incident may move or retry: issue open and assigned to the run's agent, the run is the agent's newest on the
// issue, and the agent has no pending run on it.
func incidentRetryStillValidFor(ctx context.Context, q *db.Queries, workspaceID, runID pgtype.UUID) (bool, error) {
	run, err := q.GetAgentTask(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load planned run: %w", err)
	}
	if run.Status != "failed" || !run.IssueID.Valid {
		return false, nil
	}
	states, err := q.ListIncidentRetryState(ctx, db.ListIncidentRetryStateParams{WorkspaceID: workspaceID, RunIds: []pgtype.UUID{runID}})
	if err != nil {
		return false, fmt.Errorf("read incident retry state: %w", err)
	}
	return len(states) == 1 && states[0].IssueOpen && states[0].StillAssigned && states[0].IsLatest && !states[0].Busy, nil
}

func incidentRetryStillValid(ctx context.Context, q *db.Queries, parent db.AgentTaskQueue) (bool, error) {
	if !parent.IssueID.Valid {
		return false, nil
	}
	issue, err := q.GetIssue(ctx, parent.IssueID)
	if err != nil {
		return false, fmt.Errorf("load issue: %w", err)
	}
	return incidentRetryStillValidFor(ctx, q, issue.WorkspaceID, parent.ID)
}

// IncidentRetryResult is what RetryFailedRunForIncident decided.
type IncidentRetryResult string

const (
	// IncidentRetryStarted: a successor run was created.
	IncidentRetryStarted IncidentRetryResult = "started"
	// IncidentRetryYielded: another path owns the work (a native retry, a hold, a person), so nothing was created.
	IncidentRetryYielded IncidentRetryResult = "yielded"
	// IncidentRetryPaced: the shared admission refused for now (pacing). Nothing was decided; ask again later.
	IncidentRetryPaced IncidentRetryResult = "paced"
	// IncidentRetryRefused: the shared admission refused for good (the issue's replay allowance or the lineage ceiling is spent).
	IncidentRetryRefused IncidentRetryResult = "refused"
)

// RetryFailedRunForIncident starts one more run for a failed run when its incident closes (CHE-10030). It is
// the native retry with three differences (retryOpts.incident): any failure reason, no attempt budget or lineage
// cap, and the shared fresh-replay admission. Under the parent lock it rechecks the assignment and successor
// state, and the successor insert yields to any native retry or run that holds the slot, so a native retry is never
// cancelled and no second successor is minted. detail names the refusal for IncidentRetryRefused.
func (s *TaskService) RetryFailedRunForIncident(ctx context.Context, runID pgtype.UUID) (child *db.AgentTaskQueue, result IncidentRetryResult, detail string, err error) {
	parent, err := s.Queries.GetAgentTask(ctx, runID)
	if err != nil {
		return nil, "", "", fmt.Errorf("load failed run: %w", err)
	}
	agent, err := s.Queries.GetAgent(ctx, parent.AgentID)
	if err != nil {
		return nil, "", "", fmt.Errorf("load agent: %w", err)
	}
	if _, held, herr := providerHoldBlocksAgent(ctx, s.runtimeLookup(), agent); herr != nil {
		return nil, "", "", fmt.Errorf("check provider hold: %w", herr)
	} else if held {
		return nil, "", "", ErrRerunProviderHeld
	}
	hold := &recoveryHold{}
	child, err = s.maybeRetryFailedTaskWith(ctx, parent, hold, retryOpts{incident: true})
	s.finishRecoveryClaim(ctx, hold, childID(child), child != nil, err)
	switch {
	case err != nil:
		return nil, "", "", err
	case child != nil:
		return child, IncidentRetryStarted, "", nil
	case hold.refusal == RecoveryWaitCap || hold.refusal == RecoveryWaitSpacing:
		return nil, IncidentRetryPaced, string(hold.refusal), nil
	case hold.refusal != "" && hold.refusal != RecoveryDuplicate:
		return nil, IncidentRetryRefused, string(hold.refusal), nil
	}
	return nil, IncidentRetryYielded, "", nil
}

// RerouteFailedIssueRun hands an issue whose latest run failed on fromAgent to
// toAgent and queues one run there, in one transaction (CHE-10030). A queued run
// moves with ReassignQueuedIssueTask instead. The assignee is read again under
// the issue lock, so a person's reassignment or a native retry that won the race
// is never overwritten. receipt, when set, runs in the same transaction after the move's writes; its error
// rolls the move back.
func (s *TaskService) RerouteFailedIssueRun(ctx context.Context, issue db.Issue, fromAgent, toAgent, plannedRun pgtype.UUID, expectStatus string, receipt MoveReceipt) (*RerouteFailedRunResult, error) {
	if fromAgent == toAgent {
		return nil, ErrReassignSameAgent
	}
	target, err := s.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: toAgent, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrReassignTargetUnavailable
		}
		return nil, fmt.Errorf("load target agent: %w", err)
	}
	if target.ArchivedAt.Valid || !target.RuntimeID.Valid {
		return nil, ErrReassignTargetUnavailable
	}
	var result RerouteFailedRunResult
	err = s.runInTx(ctx, func(qtx *db.Queries) error {
		live, err := qtx.LockIssueForAssigneeReassign(ctx, db.LockIssueForAssigneeReassignParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return fmt.Errorf("lock issue: %w", err)
		}
		if live.AssigneeType.String != "agent" || live.AssigneeID != fromAgent || live.Status != expectStatus {
			return ErrRerouteNotApplicable
		}
		// The failed run the move was planned for must still be the agent's newest run on the issue, with
		// nothing queued, deferred or running behind it (a native retry, a hold or a person's rerun).
		if valid, err := incidentRetryStillValidFor(ctx, qtx, issue.WorkspaceID, plannedRun); err != nil {
			return err
		} else if !valid {
			return ErrRerouteNotApplicable
		}
		active, err := qtx.ListActiveTasksByIssue(ctx, issue.ID)
		if err != nil {
			return fmt.Errorf("list active tasks: %w", err)
		}
		for _, t := range active {
			if t.AgentID == fromAgent {
				return ErrRerouteNotApplicable
			}
		}
		updated, err := qtx.UpdateIssueAssigneeToAgent(ctx, db.UpdateIssueAssigneeToAgentParams{ID: issue.ID, AgentID: toAgent, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return fmt.Errorf("update issue assignee: %w", err)
		}
		task, err := s.EnqueueIssueTaskInTx(ctx, qtx, updated)
		if err != nil {
			if errors.Is(err, ErrDuplicatePendingTask) {
				return ErrReassignTargetPendingSlotTaken
			}
			return err
		}
		result = RerouteFailedRunResult{Prev: live, Updated: updated, Task: task}
		if receipt != nil {
			if err := receipt(ctx, qtx); err != nil {
				return fmt.Errorf("record the move: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slog.Info("failed issue run rerouted",
		"issue_id", util.UUIDToString(issue.ID),
		"from_agent_id", util.UUIDToString(fromAgent),
		"to_agent_id", util.UUIDToString(toAgent),
		"task_id", util.UUIDToString(result.Task.ID))
	if result.Task.Status == "queued" {
		s.broadcastTaskEvent(ctx, protocol.EventTaskQueued, result.Task)
		s.NotifyTaskEnqueued(ctx, result.Task)
	}
	return &result, nil
}
