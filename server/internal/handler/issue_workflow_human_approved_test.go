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

func TestAgentMovesHumanInReviewToApprovedWithCardCreatedBeforeHandoff(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for name, answerBeforeHandoff := range map[string]bool{
		"card created before handoff and answered after entry": false,
		"card created and answered before handoff into review": true,
	} {
		t.Run(name, func(t *testing.T) {
			c := newHumanApprovedCase(t, "in_progress")
			options := []decisiontx.AskOption{
				{Label: "Accept plan", OptionKey: decisiontx.OptionKeyApproved},
				{Label: "Return corrections"},
			}
			raw, err := json.Marshal(options)
			if err != nil {
				t.Fatal(err)
			}
			sessionID := dbfx.Insert(t, "chat_session", testutil.Cols{
				"workspace_id": testWorkspaceID,
				"agent_id":     c.askingAgentID,
				"creator_id":   testUserID,
				"title":        "pre-handoff card",
			})
			requestID := dbfx.Insert(t, "decision_request", testutil.Cols{
				"workspace_id":     testWorkspaceID,
				"issue_id":         c.issueID,
				"asking_agent_id":  c.askingAgentID,
				"human_user_id":    testUserID,
				"chat_session_id":  sessionID,
				"ask":              "Approve plan?",
				"escalation_class": "reversible",
				"origin":           "asked",
				"status":           "open",
				"options":          string(raw),
			})
			recordAnswer := func() {
				answerID := uuid.NewString()
				dbfx.Exec(t, `INSERT INTO decision_answer (id, decision_request_id, content_snapshot, chat_message_ids, effective_at, woken_at, answered_by_user_id, chosen_option_index, answer_source)
					VALUES ($1, $2, 'answer', '{}', now() - interval '1 minute', now(), $3, 0, 'card')`, answerID, requestID, testUserID)
				dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE id = $1`, requestID)
			}
			if answerBeforeHandoff {
				recordAnswer()
			}

			// Hand off the unchanged candidate from in_progress to in_review.
			c.moveToApproved(t, map[string]any{"status": "in_review"}).Want(http.StatusOK)
			if !answerBeforeHandoff {
				recordAnswer()
			}

			var runtimeID string
			dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, c.askingAgentID).Scan(&runtimeID)
			followupTaskID := dbfx.Task(t, c.askingAgentID, testutil.Cols{
				"issue_id":            c.issueID,
				"runtime_id":          runtimeID,
				"status":              "running",
				"workflow_step":       "in_review",
				"started_at":          time.Now(),
				"originator_user_id":  testUserID,
				"accountable_user_id": testUserID,
			})
			agentUpdateIssue(t, c.issueID, c.askingAgentID, followupTaskID, map[string]any{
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
		"stale after return to in_progress and resubmit": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				updateIssueForTest(t, c.issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
				updateIssueForTest(t, c.issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"stale after description edit in place": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				updateIssueForTest(t, c.issueID, map[string]any{"description": "Revised plan text"}).Want(http.StatusOK)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"stale after PR head_changed event": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				prID := dbfx.Insert(t, "github_pull_request", testutil.Cols{
					"workspace_id": testWorkspaceID, "installation_id": time.Now().UnixNano(),
					"repo_owner": "acme", "repo_name": "multica", "pr_number": int32(time.Now().UnixNano() % 100000),
					"title": "PR candidate", "state": "open", "html_url": "https://github.com/acme/multica/pull/1",
					"pr_created_at": testutil.Raw("now() - interval '1 hour'"), "pr_updated_at": testutil.Raw("now() - interval '1 hour'"),
					"head_sha": "sha-revision-b",
				})
				dbfx.InsertNoID(t, "issue_pull_request", testutil.Cols{
					"issue_id": c.issueID, "pull_request_id": prID, "linked_at": testutil.Raw("now() - interval '1 hour'"),
				}, "issue_id = $1 AND pull_request_id = $2", c.issueID, prID)
				dbfx.Insert(t, "issue_pr_event", testutil.Cols{
					"workspace_id": testWorkspaceID, "issue_id": c.issueID, "pull_request_id": prID,
					"kind": "head_changed", "head_sha": "sha-revision-b", "base_sha": "sha-base",
					"observed_at": testutil.Raw("now()"), "dedupe_key": "head_changed|" + uuid.NewString(),
				})
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"stale after new attachment uploaded": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				dbfx.Insert(t, "attachment", testutil.Cols{
					"workspace_id": testWorkspaceID, "issue_id": c.issueID,
					"uploader_type": "agent", "uploader_id": c.askingAgentID,
					"filename": "plan-b.md", "url": "https://example.invalid/plan-b.md",
					"content_type": "text/markdown", "size_bytes": 42,
				})
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"stale after source comment edited": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				srcID := dbfx.Insert(t, "comment", testutil.Cols{
					"workspace_id": testWorkspaceID, "issue_id": c.issueID,
					"author_type": "agent", "author_id": c.askingAgentID,
					"content": "Candidate A", "type": "comment",
					"created_at": testutil.Raw("now() - interval '2 minutes'"),
					"updated_at": testutil.Raw("now() - interval '2 minutes'"),
				})
				dbfx.Exec(t, `UPDATE decision_request SET source_comment_id = $1, source_content_snapshot = 'Candidate A' WHERE id = $2`, srcID, reqID)
				dbfx.Exec(t, `UPDATE comment SET content = 'Candidate B', updated_at = now() WHERE id = $1`, srcID)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
		},
		"stale after request superseded": {
			startStatus: "in_review",
			setup: func(t *testing.T, c humanApprovedCase) map[string]any {
				reqID, _ := c.answered(t, acceptOptions, intp(0))
				otherReq, otherAns := c.answered(t, acceptOptions, intp(1))
				dbfx.Exec(t, `UPDATE decision_request SET status = 'superseded', superseded_by_decision_id = $1, superseded_by_answer_id = $2, superseded_at = now(), superseded_reason = 'superseded' WHERE id = $3`, otherReq, otherAns, reqID)
				return map[string]any{"status": "approved", "decision_request_id": reqID}
			},
			wantStatus: http.StatusForbidden,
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

func TestAgentMoveToApprovedRejectsStaleApprovalAfterRevisionAndAcceptsFreshAnswer(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newHumanApprovedCase(t, "in_review")
	dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'in_progress' WHERE id = $1`, c.askingTaskID)
	acceptOptions := []decisiontx.AskOption{
		{Label: "Accept plan", OptionKey: decisiontx.OptionKeyApproved},
		{Label: "Return corrections"},
	}

	// Cycle 1: human answers Accept on revision A.
	reqA, _ := c.answered(t, acceptOptions, intp(0))

	// Return for edits, revise to B, and resubmit via an author run with no PR-head context.
	updateIssueForTest(t, c.issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	updateIssueForTest(t, c.issueID, map[string]any{"description": "Candidate revision B"}).Want(http.StatusOK)
	c.moveToApproved(t, map[string]any{"status": "in_review"}).Want(http.StatusOK)

	// A follow-up run with no workflow_step or PR-head context passes staleVerdictRun,
	// so verifyHumanDecisionAcceptMove itself must reject revision A's request against B.
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, c.askingAgentID).Scan(&runtimeID)
	followupTaskID := dbfx.Task(t, c.askingAgentID, testutil.Cols{
		"issue_id":            c.issueID,
		"runtime_id":          runtimeID,
		"status":              "running",
		"started_at":          time.Now(),
		"originator_user_id":  testUserID,
		"accountable_user_id": testUserID,
	})
	agentUpdateIssue(t, c.issueID, c.askingAgentID, followupTaskID, map[string]any{
		"status":              "approved",
		"decision_request_id": reqA,
	}).Want(http.StatusForbidden)
	wantIssueStatus(t, c.issueID, "in_review")

	// Fresh accept answer for revision B succeeds and queues the approved handler.
	reqB, _ := c.answered(t, acceptOptions, intp(0))
	agentUpdateIssue(t, c.issueID, c.askingAgentID, followupTaskID, map[string]any{
		"status":              "approved",
		"decision_request_id": reqB,
	}).Want(http.StatusOK)
	wantIssueStatus(t, c.issueID, "approved")
	queuedRuns := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, c.issueID, c.approvedHandlerID)
	if queuedRuns != 1 {
		t.Fatalf("queued runs for approved handler = %d, want 1", queuedRuns)
	}
}
