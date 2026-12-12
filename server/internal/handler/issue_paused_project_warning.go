package handler

import (
	"github.com/multica-ai/multica/server/internal/issuestatus"
)

// pausedProjectTodoWarning is the warning a write returns when it leaves an
// issue in todo inside a paused project (CHE-12670). A paused project admits
// no agent runs, so the issue waits until the project resumes. The write is
// allowed: the warning only makes the wait visible to the caller.
func pausedProjectTodoWarning(resp IssueResponse) []string {
	if resp.Status != issuestatus.Todo || !resp.ProjectPaused {
		return nil
	}
	return []string{"This issue is in todo inside a paused project; a paused project admits no agent runs, so it waits until the project resumes. Resume the project or move the issue to an active project."}
}

// IssueUpdateResponse is the body of a single-issue update: the issue plus any
// warnings about where the write left it.
type IssueUpdateResponse struct {
	IssueResponse
	Warnings []string `json:"warnings,omitempty"`
}
