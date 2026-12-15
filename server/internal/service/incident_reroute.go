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

// RerouteFailedIssueRun hands an issue whose latest run failed on fromAgent to
// toAgent and queues one run there, in one transaction (CHE-10030). A queued run
// moves with ReassignQueuedIssueTask instead. The assignee is read again under
// the issue lock, so a person's reassignment or a native retry that won the race
// is never overwritten.
func (s *TaskService) RerouteFailedIssueRun(ctx context.Context, issue db.Issue, fromAgent, toAgent pgtype.UUID) (*RerouteFailedRunResult, error) {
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
		if live.AssigneeType.String != "agent" || live.AssigneeID != fromAgent {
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
