package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12607: the intake_po and outcome_measured entry gates, through the
// status write.

func intakePOSteps(mode string) []map[string]any {
	return []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "entry": []map[string]any{gate("intake_po", mode)}},
		{"status_key": "in_progress"},
		{"status_key": "blocked"},
	}
}

func outcomeSteps(mode string) []map[string]any {
	return []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress"},
		{"status_key": "done", "entry": []map[string]any{gate("outcome_measured", mode)}},
		{"status_key": "blocked"},
	}
}

func moveIssue(t *testing.T, issueID, status string) *testutil.Response {
	t.Helper()
	return testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, withURLParam(newRequest("PUT", "/api/issues/"+issueID, map[string]any{"status": status}), "id", issueID)))
}

func TestIntakePOGateRefusesFeatWithoutLines(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 12607001, intakePOSteps("block"))
	dbfx.Exec(t, `UPDATE issue SET title='feat(x): add a thing' WHERE id=$1`, c.issueID)

	res := moveIssue(t, c.issueID, "todo")
	res.Want(http.StatusConflict)
	if got := failedGuards(t, res); len(got) != 1 || got[0] != "intake_po" {
		t.Fatalf("failed guards = %v; body %s", got, res.Text())
	}
	wantIssueStatus(t, c.issueID, "backlog")

	addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), "Problem: runs ping-pong\nGUI parity: Checks sheet\nMetric: runs per done p50 <= 8", "2026-01-01T00:00:00Z")
	moveIssue(t, c.issueID, "todo").Want(http.StatusOK)
	wantIssueStatus(t, c.issueID, "todo")
}

func TestIntakePOGateBypassesBugFixCiChore(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for i, title := range []string{"bug(x): a", "fix(x): a", "ci(x): a", "chore: a"} {
		c := newEdgeCase(t, int64(12607010+i), intakePOSteps("block"))
		dbfx.Exec(t, `UPDATE issue SET title=$2 WHERE id=$1`, c.issueID, title)
		moveIssue(t, c.issueID, "todo").Want(http.StatusOK)
	}
}

func TestOutcomeMeasuredGateNeedsDeployedAppliedMeasuredSinceMerged(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 12607020, outcomeSteps("block"))
	c.enter(t, "in_progress")
	markEntered(t, c.issueID, "merged", "2026-01-02T00:00:00Z")
	// Evidence from before the merge does not count.
	addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), "Deployed: abcdef1\nApplied: flag on\nMeasured: 6 source: https://example.test/q", "2026-01-01T00:00:00Z")

	res := moveIssue(t, c.issueID, "done")
	res.Want(http.StatusConflict)
	if got := failedGuards(t, res); len(got) != 1 || got[0] != "outcome_measured" {
		t.Fatalf("failed guards = %v; body %s", got, res.Text())
	}
	wantIssueStatus(t, c.issueID, "in_progress")

	addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), "Deployed: abcdef1 on the live host\nApplied: intake_po=block\nMeasured: 6 runs per done, source: https://example.test/q", "2026-01-03T00:00:00Z")
	moveIssue(t, c.issueID, "done").Want(http.StatusOK)
	wantIssueStatus(t, c.issueID, "done")
}

func TestRefuseAgentOwnedCommentGivesTheCommand(t *testing.T) {
	task := &db.AgentTaskQueue{}
	rec := httptest.NewRecorder()
	if !refuseAgentOwnedComment(rec, task, "Please re-run the failed checks") {
		t.Fatal("an agent-owned ask from a task run must be refused")
	}
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "multica git ci rerun") {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
	for name, tc := range map[string]struct {
		task *db.AgentTaskQueue
		text string
	}{
		"no task":         {nil, "please re-run the failed checks"},
		"chat lane":       {&db.AgentTaskQueue{ChatSessionID: pgtype.UUID{Valid: true}}, "please re-run the failed checks"},
		"plain comment":   {task, "Checks are green; ready to merge"},
		"hard escalation": {task, "Update the draft PR and merge it into the default branch"},
	} {
		rec := httptest.NewRecorder()
		if refuseAgentOwnedComment(rec, tc.task, tc.text) {
			t.Errorf("%s: must not be refused", name)
		}
	}
}

// pausedTodoCase is an issue in a paused project whose workflow has a todo step.
func pausedTodoCase(t *testing.T, id int64) (c edgeCase, projectID string) {
	t.Helper()
	c = newEdgeCase(t, id, intakePOSteps("off"))
	dbfx.QueryRow(t, `SELECT project_id::text FROM issue WHERE id = $1`, c.issueID).Scan(&projectID)
	dbfx.Exec(t, `UPDATE project SET status = 'paused' WHERE id = $1`, projectID)
	return c, projectID
}

func pausedWarnings(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'entry_gate_warning' AND details::text LIKE '%project_active%'`, issueID)
}

// L4 (CHE-12607): a person moving an issue to todo in a paused project is
// allowed, with one entry_gate_warning that names the paused project. An
// agent's write is refused by the project write guard before any gate.
func TestPausedProjectIntakeWarnsOnTodo(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c, _ := pausedTodoCase(t, 12607040)

	moveIssue(t, c.issueID, "todo").Want(http.StatusForbidden)
	wantIssueStatus(t, c.issueID, "backlog")

	updateIssueForTest(t, c.issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)
	wantIssueStatus(t, c.issueID, "todo")
	if n := pausedWarnings(t, c.issueID); n != 1 {
		t.Fatalf("paused-project warnings = %d, want 1", n)
	}
}

// L4 (CHE-12607), create path: a person creating an issue on todo in a paused
// project gets the same single warning; an active project gets none.
func TestPausedProjectIntakeWarnsOnCreate(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c, projectID := pausedTodoCase(t, 12607041)
	create := func(project string) string {
		var created struct {
			ID string `json:"id"`
		}
		body := map[string]any{"title": "paused intake " + workflowTestSuffix(), "project_id": project, "status": "todo"}
		testutil.Call(t, testHandler.CreateIssue, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, body)).Want(http.StatusCreated).JSON(&created)
		return created.ID
	}
	if n := pausedWarnings(t, create(projectID)); n != 1 {
		t.Fatalf("paused-project create warnings = %d, want 1", n)
	}
	dbfx.Exec(t, `UPDATE project SET status = 'in_progress' WHERE id = $1`, projectID)
	if n := pausedWarnings(t, create(projectID)); n != 0 {
		t.Fatalf("active-project create warnings = %d, want 0", n)
	}
	_ = c
}
