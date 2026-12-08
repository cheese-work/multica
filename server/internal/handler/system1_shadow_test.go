package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func answerOnCardRow(t *testing.T, requestID string, option *int) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO decision_answer (decision_request_id, answered_by_user_id, answer_source, chat_message_ids, content_snapshot, effective_at, chosen_option_index)
		VALUES ($1, $2, 'card', '{}', 'x', clock_timestamp(), $3)`, requestID, testUserID, option)
}

func postOrderedAsk(t *testing.T, fixture requestCoreFixture, ask decisiontx.Ask) *testutil.Response {
	t.Helper()
	request := newRequest(http.MethodPost, "/api/decisions", map[string]any{"issue_id": fixture.issueID, "session_id": fixture.sessionID, "ask": ask, "escalation_class": "reversible"})
	request.Header.Set("X-Actor-Source", "task_token")
	request.Header.Set("X-Agent-ID", fixture.agentID)
	request.Header.Set("X-Task-ID", fixture.taskID)
	return testutil.Call(t, testHandler.RequestDecision, request)
}

func firstOption(t *testing.T, requestID string) string {
	t.Helper()
	var first string
	dbfx.QueryRow(t, `SELECT ask_json->'options'->0->>'label' FROM decision_request WHERE id = $1`, requestID).Scan(&first)
	return first
}

// recommended_option determines the stored order; the prose is never read.
func TestSystem1StructuredOptionIsAuthoritative(t *testing.T) {
	fixture := newRequestCoreFixture(t, false)
	ask := fixture.unorderedAsk() // options Proceed, Hold
	ask.RecommendedOption = "hold"
	ask.Recommendation = "Proceed is fine too"
	var created map[string]any
	postOrderedAsk(t, fixture, ask).Want(http.StatusCreated).JSON(&created)
	requestID := created["id"].(string)
	if got := firstOption(t, requestID); got != "Hold" {
		t.Fatalf("first option = %s, want Hold", got)
	}
}

// An ask whose recommended option is not named by recommended_option is refused, whatever the prose says.
func TestSystem1UnstructuredRecommendationIsRefused(t *testing.T) {
	for name, mutate := range map[string]func(*decisiontx.Ask){
		"prose names one option": func(a *decisiontx.Ask) { a.RecommendedOption, a.Recommendation = "", "Hold" },
		"prose misleads": func(a *decisiontx.Ask) {
			a.RecommendedOption, a.Recommendation = "", "Proceed is risky; I recommend Hold"
		},
		"prose uses a contrast": func(a *decisiontx.Ask) {
			a.RecommendedOption, a.Recommendation = "", "I recommend Hold rather than Proceed"
		},
		"prose names no option":      func(a *decisiontx.Ask) { a.RecommendedOption, a.Recommendation = "", "Whichever is cheaper." },
		"blank recommended_option":   func(a *decisiontx.Ask) { a.RecommendedOption = "  " },
		"unknown recommended_option": func(a *decisiontx.Ask) { a.RecommendedOption = "Sometime" },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newRequestCoreFixture(t, false) // one open intent per request
			ask := fixture.unorderedAsk()
			mutate(&ask)
			postOrderedAsk(t, fixture, ask).Want(http.StatusBadRequest)
		})
	}
}

func TestWorkflowRoutingDoesNotWriteShadowObservation(t *testing.T) {
	reviewer := seededReadyAgentID(t)
	wf := createTestWorkflowSteps(t, "System1 "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"}, {"status_key": "in_progress"},
		{"status_key": "in_review", "handler": map[string]any{"type": "agent", "id": reviewer}, "instructions": "Review."},
	})
	projectID := createWorkflowTestProject(t, "System1 project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	issueID := createIssueForTimeline(t, "system1 routing "+workflowTestSuffix())
	dbfx.Exec(t, `UPDATE issue SET project_id = $2, status = 'in_progress' WHERE id = $1`, issueID, projectID)
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM system1_observation WHERE subject_id = $1`, issueID) })

	req := withURLParam(newRequest(http.MethodPatch, "/api/issues/"+issueID, map[string]any{"status": "in_review", "suppress_run": true}), "id", issueID)
	req.Header.Set("X-Actor-Source", "interactive_jwt")
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
	if n := dbfx.Count(t, `SELECT count(*) FROM issue WHERE id = $1 AND status = 'in_review' AND assignee_type = 'agent' AND assignee_id = $2`, issueID, reviewer); n != 1 {
		t.Fatal("workflow did not apply status and handler")
	}

	// A person can still replace the handler.
	req = withURLParam(newRequest(http.MethodPatch, "/api/issues/"+issueID, map[string]any{"assignee_type": "member", "assignee_id": testUserID}), "id", issueID)
	req.Header.Set("X-Actor-Source", "interactive_jwt")
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
	if n := dbfx.Count(t, `SELECT count(*) FROM issue WHERE id = $1 AND assignee_type = 'member' AND assignee_id = $2`, issueID, testUserID); n != 1 {
		t.Fatal("manual reassignment was not applied")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM system1_observation WHERE kind = 'routing' AND subject_id = $1`, issueID); n != 0 {
		t.Fatalf("routing wrote %d shadow observations", n)
	}
	_ = context.Background
}
