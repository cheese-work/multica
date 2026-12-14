package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// refreshStickyAuthor keeps the issue's sticky author on the agent that just
// finished a work run on it (CHE-12408), so an author who took the issue over
// without a recorded move (a reassignment made before the sticky row existed,
// a live-executor fallback) still gets it back after a review round.
//
// Only the author's own work refreshes the row: the issue must still sit on the
// author step the run was bound to, held by the run's agent, which is not the
// Router (CHE-12075). A run that finishes after the issue moved on (a
// reviewer's comment run that was bound to the author step) never replaces the
// author; the move to review records the outgoing author itself, from the
// verified mover. The write is skipped when the sticky row already names the
// agent or was set after the run was queued (a newer author the run must not
// overwrite). It runs after the completion commit and is best effort: a failure
// is logged, never returned.
func (s *TaskService) refreshStickyAuthor(ctx context.Context, task db.AgentTaskQueue) {
	if !task.IssueID.Valid || !task.AgentID.Valid || !task.WorkflowStep.Valid || task.ChatSessionID.Valid {
		return
	}
	issue, err := s.Queries.GetIssue(ctx, task.IssueID)
	if err != nil {
		return
	}
	def, _, err := issueworkflow.ForIssue(ctx, s.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil || def == nil {
		return
	}
	if step, ok := def.Step(task.WorkflowStep.String); !ok || step.Handler.Type != issueworkflow.HandlerAuthor {
		return
	}
	if issue.Status != task.WorkflowStep.String || !issue.AssigneeID.Valid || !issue.AssigneeType.Valid ||
		issue.AssigneeType.String != issueworkflow.HandlerAgent || issue.AssigneeID != task.AgentID {
		return
	}
	ws, err := s.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return
	}
	var settings map[string]any
	_ = json.Unmarshal(ws.Settings, &settings)
	if isRoutingAgent(RoutingAgentFromSettings(settings), util.UUIDToString(task.AgentID)) {
		return
	}
	sticky, err := s.Queries.GetIssueStepAssignee(ctx, db.GetIssueStepAssigneeParams{
		IssueID: issue.ID, StatusKey: issueworkflow.AuthorStepKey, WorkspaceID: issue.WorkspaceID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return
	case sticky.AssigneeType == issueworkflow.HandlerAgent && sticky.AssigneeID == task.AgentID:
		return
	case sticky.UpdatedAt.Valid && task.CreatedAt.Valid && sticky.UpdatedAt.Time.After(task.CreatedAt.Time):
		// Someone named an author after this run was queued: keep that one.
		return
	}
	author := issueworkflow.StepAssignee{Type: issueworkflow.HandlerAgent, ID: task.AgentID}
	if err := issueworkflow.SetStepAssignee(ctx, s.Queries, issue.WorkspaceID, issue.ID, issueworkflow.AuthorStepKey, author, issueworkflow.HandlerAgent, task.AgentID); err != nil {
		slog.Warn("complete task: refresh sticky author failed",
			"task_id", util.UUIDToString(task.ID), "issue_id", util.UUIDToString(issue.ID), "error", err)
	}
}

// isRoutingAgent reports whether agentID is the configured Router: the primary,
// the fallback or an override.
func isRoutingAgent(cfg RoutingAgentConfig, agentID string) bool {
	if cfg.AgentID == "" {
		return false
	}
	if agentID == cfg.AgentID || agentID == cfg.FallbackAgentID {
		return true
	}
	for _, id := range cfg.Overrides {
		if id == agentID {
			return true
		}
	}
	return false
}
