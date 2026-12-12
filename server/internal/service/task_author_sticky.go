package service

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// refreshStickyAuthor keeps the issue's sticky author on the agent that just
// finished a work run on it (CHE-12408), so an author who took the issue over
// without a recorded move (a reassignment made before the sticky row existed,
// a live-executor fallback) still gets it back after a review round.
//
// It writes only when the run's agent is the issue's current assignee, the
// issue still sits on the author step the run was bound to (a run that moved
// the issue to blocked or on to review changed the step, so it did not finish
// the author's work), the agent is not the Router (CHE-12075), and the sticky
// row names someone else. It runs after the completion commit and is best
// effort: a failure is logged, never returned.
func (s *TaskService) refreshStickyAuthor(ctx context.Context, task db.AgentTaskQueue) {
	if !task.IssueID.Valid || !task.AgentID.Valid || !task.WorkflowStep.Valid || task.ChatSessionID.Valid {
		return
	}
	issue, err := s.Queries.GetIssue(ctx, task.IssueID)
	if err != nil {
		return
	}
	if issue.Status != task.WorkflowStep.String || !issue.AssigneeID.Valid || !issue.AssigneeType.Valid ||
		issue.AssigneeType.String != issueworkflow.HandlerAgent || issue.AssigneeID != task.AgentID {
		return
	}
	def, _, err := issueworkflow.ForIssue(ctx, s.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil || def == nil {
		return
	}
	if step, ok := def.Step(issue.Status); !ok || step.Handler.Type != issueworkflow.HandlerAuthor {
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
	sticky, err := issueworkflow.StickyStepAssignee(ctx, s.Queries, issue.WorkspaceID, issue.ID, issueworkflow.AuthorStepKey)
	if err != nil || (sticky != nil && sticky.Type == issueworkflow.HandlerAgent && sticky.ID == task.AgentID) {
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
