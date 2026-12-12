package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestPausedProjectTodoWarning(t *testing.T) {
	if got := pausedProjectTodoWarning(IssueResponse{Status: "todo", ProjectPaused: true}); len(got) != 1 || !strings.Contains(got[0], "paused project") {
		t.Fatalf("todo in a paused project: got %v, want one paused-project warning", got)
	}
	for _, resp := range []IssueResponse{
		{Status: "todo"},
		{Status: "in_progress", ProjectPaused: true},
	} {
		if got := pausedProjectTodoWarning(resp); got != nil {
			t.Errorf("%+v: got %v, want no warning", resp, got)
		}
	}
}

// CHE-12670 (c): creating or moving a todo issue into a paused project warns.
func TestPausedProjectTodoWarning_CreateAndMove(t *testing.T) {
	paused := dbfx.Project(t, "Paused warn project", testutil.Cols{"status": "paused"})
	active := dbfx.Project(t, "Active warn project", testutil.Cols{"status": "in_progress"})

	var created CreateIssueResponse
	testutil.Call(t, testHandler.CreateIssue, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "chore: paused warn create", "status": "todo", "project_id": paused,
	})).Want(http.StatusCreated).JSON(&created)
	if len(created.Warnings) != 1 {
		t.Fatalf("create into a paused project: warnings = %v, want one", created.Warnings)
	}
	var okCreated CreateIssueResponse
	testutil.Call(t, testHandler.CreateIssue, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "chore: paused warn active create", "status": "todo", "project_id": active,
	})).Want(http.StatusCreated).JSON(&okCreated)
	if len(okCreated.Warnings) != 0 {
		t.Fatalf("create into an active project: warnings = %v, want none", okCreated.Warnings)
	}

	// Moving an issue in an active project into the paused project warns; a
	// later edit that leaves project and status alone does not.
	var moved IssueUpdateResponse
	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+okCreated.ID, map[string]any{"project_id": paused}), "id", okCreated.ID)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK).JSON(&moved)
	if len(moved.Warnings) != 1 {
		t.Fatalf("move into a paused project: warnings = %v, want one", moved.Warnings)
	}
	var edited IssueUpdateResponse
	req = withURLParam(newRequest(http.MethodPut, "/api/issues/"+okCreated.ID, map[string]any{"priority": "high"}), "id", okCreated.ID)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK).JSON(&edited)
	if len(edited.Warnings) != 0 {
		t.Fatalf("unrelated edit: warnings = %v, want none", edited.Warnings)
	}
}
