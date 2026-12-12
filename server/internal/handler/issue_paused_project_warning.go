package handler

import (
	"context"
	"log/slog"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const pausedProjectTodoWarningText = "This issue is in todo inside a paused project; a paused project admits no agent runs, so it waits until the project resumes. Resume the project or move the issue to an active project."

// pausedProjectTodoWarning is the warning a write returns when it leaves an
// issue in todo inside a paused project (CHE-12670). A paused project admits
// no agent runs, so the issue waits until the project resumes. The write is
// allowed: the warning only makes the wait visible to the caller. It reads the
// project row itself, so it does not depend on how a response was filled. A
// failed read warns nothing: the warning is a hint and must not fail a write.
func (h *Handler) pausedProjectTodoWarning(ctx context.Context, issue db.Issue) []string {
	if issue.Status != issuestatus.Todo || !issue.ProjectID.Valid {
		return nil
	}
	project, err := h.Queries.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: issue.ProjectID, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		slog.Warn("paused project warning: load project failed", "issue_id", uuidToString(issue.ID), "error", err)
		return nil
	}
	if project.Status != "paused" {
		return nil
	}
	return []string{pausedProjectTodoWarningText}
}

// IssueUpdateResponse is the body of a single-issue update: the issue plus any
// warnings about where the write left it.
type IssueUpdateResponse struct {
	IssueResponse
	Warnings []string `json:"warnings,omitempty"`
}
