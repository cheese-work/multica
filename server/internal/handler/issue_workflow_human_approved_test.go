package handler

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12434: an issue on a human_by_role in_review step (matching Plan (gstack),
// whose in_review edges only return to in_progress) moves to approved when an
// agent cites a live human decision answer on the same issue whose chosen
// option is a typed accept, and starts the approved step handler's run.

type humanApprovedCase struct {
	issueID           string
	askingAgentID     string
	askingTaskID      string
	approvedHandlerID string
}

func newHumanApprovedCase(t *testing.T, status string) humanApprovedCase {
	t.Helper()
	createTestCustomStatus(t, "approved", "started")
	askingAgentID := seededReadyAgentID(t)
	approvedHandlerID := dbfx.Agent(t, "approved handler "+workflowTestSuffix(), testRuntimeID)
	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "edges": []map[string]any{
			{"to": "in_review", "guard": "agent_done"},
		}},
		{"status_key": "in_review", "handler": map[string]any{"type": "human_by_role"}, "edges": []map[string]any{
			{"to": "in_progress", "guard": "agent_done"},
		}},
		{"status_key": "approved", "handler": map[string]any{"type": "agent", "id": approvedHandlerID}, "edges": []map[string]any{
			{"to": "done", "guard": "agent_done"},
		}},
		{"status_key": "blocked"},
		{"status_key": "done"},
	}
	wf := createTestWorkflowSteps(t, "Plan gstack "+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "Plan gstack project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	issueID := dbfx.Issue(t, "human approved candidate", testutil.Cols{
		"project_id":    projectID,
		"status":        status,
		"assignee_type": "member",
		"assignee_id":   testUserID,
	})
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, askingAgentID).Scan(&runtimeID)
	taskID := dbfx.Task(t, askingAgentID, testutil.Cols{
		"issue_id":            issueID,
		"runtime_id":          runtimeID,
		"status":              "running",
		"workflow_step":       status,
		"started_at":          time.Now(),
		"originator_user_id":  testUserID,
		"accountable_user_id": testUserID,
	})
	return humanApprovedCase{
		issueID:           issueID,
		askingAgentID:     askingAgentID,
		askingTaskID:      taskID,
		approvedHandlerID: approvedHandlerID,
	}
}

func (c humanApprovedCase) answered(t *testing.T, options []decisiontx.AskOption, optionIndex *int) (requestID, answerID string) {
	t.Helper()
	raw, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return insertAnsweredCard(t, c.issueID, c.askingAgentID, string(raw), optionIndex)
}

func (c humanApprovedCase) moveToApproved(t *testing.T, body map[string]any) *testutil.Response {
	t.Helper()
	return agentUpdateIssue(t, c.issueID, c.askingAgentID, c.askingTaskID, body)
}

func TestAgentMovesHumanInReviewToApprovedAfterAnsweredAcceptCard(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	t.Run("option_key approved", func(t *testing.T) {
		c := newHumanApprovedCase(t, "in_review")
		// Without citing a decision request, an agent write from in_review to approved is refused.
		c.moveToApproved(t, map[string]any{"status": "approved"}).Want(http.StatusBadRequest)
		wantIssueStatus(t, c.issueID, "in_review")

		options := []decisiontx.AskOption{
			{Label: "Accept plan", OptionKey: decisiontx.OptionKeyApproved},
			{Label: "Return corrections"},
		}
		requestID, _ := c.answered(t, options, intp(0))

		c.moveToApproved(t, map[string]any{
			"status":              "approved",
			"decision_request_id": requestID,
		}).Want(http.StatusOK)

		gotStatus, gotType, gotAssignee := issueStatusAndAssignee(t, c.issueID)
		if gotStatus != "approved" {
			t.Fatalf("status = %q, want approved", gotStatus)
		}
		if gotType != "agent" || gotAssignee != c.approvedHandlerID {
			t.Fatalf("assignee = (%q, %q), want (agent, %q)", gotType, gotAssignee, c.approvedHandlerID)
		}
		queuedRuns := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, c.issueID, c.approvedHandlerID)
		if queuedRuns != 1 {
			t.Fatalf("queued runs for approved handler = %d, want 1", queuedRuns)
		}
	})

	t.Run("typed server_action issue.status.set approved", func(t *testing.T) {
		c := newHumanApprovedCase(t, "in_review")
		action := &decisiontx.OptionAction{Type: decisiontx.ActionStatusSet}
		action.Params.Status = "approved"
		options := []decisiontx.AskOption{
			{Label: "Accept plan", AfterChoice: decisiontx.AfterServerAction, Action: action},
			{Label: "Return corrections"},
		}
		requestID, _ := c.answered(t, options, intp(0))

		c.moveToApproved(t, map[string]any{
			"status":              "approved",
			"decision_request_id": requestID,
		}).Want(http.StatusOK)

		wantIssueStatus(t, c.issueID, "approved")
		queuedRuns := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, c.issueID, c.approvedHandlerID)
		if queuedRuns != 1 {
			t.Fatalf("queued runs for approved handler = %d, want 1", queuedRuns)
		}
	})
}

func TestAgentMoveToApprovedFromHumanInReviewRefusedWithoutValidHumanAnswer(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	acceptOptions := []decisiontx.AskOption{
		{Label: "Accept plan", OptionKey: decisiontx.OptionKeyApproved},
		{Label: "Return corrections"},
	}

	cases := map[string]struct {
		startStatus string
		setup       func(t *testing.T, c humanApprovedCase) map[string]any
		wantStatus  int
	}{
		"missing decision_request_id": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				c.answered(t, acceptOptions, intp(0))
				return map[string]any{"status": "approved"}
			},
			wantStatus: http.StatusBadRequest,
		},
		"malformed decision_request_id": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				return map[string]any{"status": "approved", "decision_request_id": "not-a-uuid"}
			},
			wantStatus: http.StatusBadRequest,
		},
		"unknown decision_request_id": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				return map[string]any{"status": "approved", "decision_request_id": uuid.NewString()}
			},
			wantStatus: http.StatusForbidden,
		},
		"request on another issue": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				other := dbfx.Issue(t, "other issue", testutil.Cols{"status": "in_review"})
				raw, _ := json.Marshal(acceptOptions)
				reqID, _ := insertAnsweredCard(t, other, c.askingAgentID, string(raw), intp(0))
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"request is still open": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, ansID := c.answered(t, acceptOptions, intp(0))
				dbfx.Exec(t, `DELETE FROM decision_answer WHERE id = $1`, ansID)
				dbfx.Exec(t, `UPDATE decision_request SET status = 'open' WHERE id = $1`, reqID)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"answer is disclaimed": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, ansID := c.answered(t, acceptOptions, intp(0))
				dbfx.Exec(t, `UPDATE decision_answer SET disclaimed_at = now() WHERE id = $1`, ansID)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"answer is not yet effective": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, ansID := c.answered(t, acceptOptions, intp(0))
				dbfx.Exec(t, `UPDATE decision_answer SET effective_at = now() + interval '5 minutes' WHERE id = $1`, ansID)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"other option chosen": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(1))
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"free-text answer without chosen option": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, nil)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"untyped label alone without option_key or server_action": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				untyped := []decisiontx.AskOption{{Label: "Accept reporting"}, {Label: "Return corrections"}}
				reqID, _ := c.answered(t, untyped, intp(0))
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"answer not recorded by a person": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, ansID := c.answered(t, acceptOptions, intp(0))
				dbfx.Exec(t, `UPDATE decision_answer SET answered_by_user_id = NULL, answer_source = 'default_apply', source_chat_session_id = NULL, chat_message_ids = '{}' WHERE id = $1`, ansID)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"non-human authority request": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				dbfx.Exec(t, `UPDATE decision_request SET authority = 'agents' WHERE id = $1`, reqID)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"issue not on a human_by_role step": {
			startStatus: "in_progress",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusBadRequest,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newHumanApprovedCase(t, tc.startStatus)
			body := tc.setup(t, c)
			c.moveToApproved(t, body).Want(tc.wantStatus)
			wantIssueStatus(t, c.issueID, tc.startStatus)
		})
	}
}
