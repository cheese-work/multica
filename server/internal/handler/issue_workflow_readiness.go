package handler

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// shouldSkipTodoOnPromotion reports whether a promotion from backlog into todo
// already satisfies Readiness=ready and every execution prerequisite so it can
// bypass the mechanical todo triage hop straight into in_progress (CHE-11882).
func (h *Handler) shouldSkipTodoOnPromotion(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, def issueworkflow.Definition, project db.Project, statusExplicit, assigneeTouched, projectMoving bool, caller workflowCaller) (bool, error) {
	if prev.Status != issuestatus.Backlog || projectMoving || !statusExplicit ||
		!params.Status.Valid || params.Status.String != issuestatus.Todo ||
		prev.TriageState.Valid || caller.enterCurrent || caller.handoffAssignee != nil ||
		!prev.ProjectID.Valid || !project.ID.Valid || project.ArchivedAt.Valid || service.ProjectInactive(project.Status) ||
		!def.Has(issuestatus.InProgress) {
		return false, nil
	}
	todoStep, ok := def.Step(issuestatus.Todo)
	inProgressStep, inProgOK := def.Step(issuestatus.InProgress)
	if !ok || !inProgOK || (todoStep.Handler.Type != issueworkflow.HandlerAgent && todoStep.Handler.Type != issueworkflow.HandlerSquad) || len(todoStep.Entry) > 0 || len(inProgressStep.Entry) > 0 {
		return false, nil
	}
	policy, err := service.TodoSkipPolicyForWorkspace(ctx, q, prev.WorkspaceID)
	if err != nil {
		return false, err
	}
	ready, err := service.HasIssueReadinessReady(ctx, q, prev.WorkspaceID, prev.Properties)
	if err != nil || !ready {
		return false, err
	}
	labels, err := q.ListLabelsByIssue(ctx, db.ListLabelsByIssueParams{IssueID: prev.ID, WorkspaceID: prev.WorkspaceID})
	if err != nil {
		return false, err
	}
	if service.HasTodoBypassBlockerLabel(labels, policy) {
		return false, nil
	}
	if blocked, err := q.HasOpenIssueBlockers(ctx, db.HasOpenIssueBlockersParams{WorkspaceID: prev.WorkspaceID, IssueID: prev.ID}); err != nil || blocked {
		return false, err
	}
	if openDec, err := q.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{WorkspaceID: prev.WorkspaceID, IssueID: prev.ID}); err != nil || openDec {
		return false, err
	}

	var resolvedType string
	var resolvedID pgtype.UUID
	var resolved bool
	if inProgressStep.HandsOff() {
		humans, err := h.workflowHumans(ctx, q, inProgressStep, project, prev.WorkspaceID, prev.RequestedByID, subjectOf(prev))
		if err != nil {
			return false, err
		}
		resolvedType, resolvedID, resolved = issueworkflow.ResolveHandler(inProgressStep, project, prev.CreatorType, prev.CreatorID, humans)
		if resolved && h.handoffTargetRetired(ctx, q, prev.WorkspaceID, resolvedType, resolvedID) {
			resolved = false
			resolvedType = ""
			resolvedID = pgtype.UUID{}
		}
	}
	hasExpectedAgent := resolved && resolvedType == issueworkflow.HandlerAgent && resolvedID.Valid

	if assigneeTouched {
		return service.EligibleTodoSkipAssignee(ctx, q, prev.WorkspaceID, params.AssigneeType.String, params.AssigneeID, resolvedID, hasExpectedAgent, policy)
	}
	if prev.AssigneeID.Valid {
		ok, err := service.EligibleTodoSkipAssignee(ctx, q, prev.WorkspaceID, prev.AssigneeType.String, prev.AssigneeID, resolvedID, hasExpectedAgent, policy)
		if err != nil || !ok {
			return false, err
		}
	}
	if !resolved {
		return !inProgressStep.HandsOff() && prev.AssigneeID.Valid, nil
	}
	return service.EligibleTodoSkipAssignee(ctx, q, prev.WorkspaceID, resolvedType, resolvedID, resolvedID, hasExpectedAgent, policy)
}
