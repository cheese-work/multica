package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// --no-start (suppress_run) starts no run, including the run of a workflow
// step's handler (CHE-4964), unless the caller is an agent run working this
// issue that hands it to another agent: that move is the handler's request,
// and nobody else would start the run (CHE-12090). Without the flag the
// handler's run always starts.
func TestNoStartSuppressesHandoffRunForEveryHandler(t *testing.T) {
	seedTestCatalog(t)
	handlerID := seededReadyAgentID(t)
	actorID := dbfx.Agent(t, "no-start actor "+workflowTestSuffix(), handlerTestRuntimeID(t))

	const (
		asMember       = "member"
		asHandler      = "handler"                   // the actor is the step's handler itself
		asOther        = "other agent on this issue" // e.g. the author handing off to its reviewer
		asOtherOutside = "other agent on another issue"
	)
	cases := []struct {
		name    string
		actor   string
		handoff bool
		noStart bool
		wantRun bool
	}{
		{"handoff, other agent on this issue, no-start", asOther, true, true, true},
		{"handoff, other agent on this issue, start", asOther, true, false, true},
		{"handoff, other agent on another issue, no-start", asOtherOutside, true, true, false},
		{"handoff, other agent on another issue, start", asOtherOutside, true, false, true},
		{"handoff, member, no-start", asMember, true, true, false},
		{"handoff, member, start", asMember, true, false, true},
		{"handoff, actor is handler, no-start", asHandler, true, true, false},
		{"handoff, actor is handler, start", asHandler, true, false, true},
		{"no handoff, member, no-start", asMember, false, true, false},
		{"no handoff, member, start", asMember, false, false, true},
	}
	for _, writer := range issueWriters {
		for _, tc := range cases {
			t.Run(writer.name+"/"+tc.name, func(t *testing.T) {
				projectID := createWorkflowTestProject(t, "No-start project "+workflowTestSuffix())
				if tc.handoff {
					setColumnHandoff(t, projectID, "in_review", handToAgent(handlerID, "Review it.")).Want(http.StatusOK)
				}
				issueID := dbfx.Issue(t, "no-start "+tc.name, testutil.Cols{"project_id": projectID, "status": "in_progress"})

				headers := map[string]string{}
				if tc.actor != asMember {
					actingAgent := actorID
					if tc.actor == asHandler {
						actingAgent = handlerID
					}
					runIssueID := issueID
					if tc.actor == asOtherOutside {
						runIssueID = dbfx.Issue(t, "no-start caller issue "+tc.name, testutil.Cols{"project_id": projectID, "status": "in_progress"})
					}
					taskID := dbfx.Task(t, actingAgent, testutil.Cols{
						"issue_id": runIssueID, "runtime_id": handlerTestRuntimeID(t), "status": "running", "workflow_step": "in_progress",
					})
					headers = map[string]string{"X-Actor-Source": "task_token", "X-Agent-ID": actingAgent, "X-Task-ID": taskID}
				}

				body := map[string]any{}
				if tc.handoff {
					body["status"] = "in_review"
				} else {
					body["assignee_type"], body["assignee_id"] = "agent", handlerID
				}
				if tc.noStart {
					body["suppress_run"] = true
				}
				writer.write(t, issueID, body, headers).Want(http.StatusOK)

				if runs := len(pendingStepRuns(t, issueID, handlerID)); (runs == 1) != tc.wantRun {
					t.Fatalf("handler runs = %d, want run=%v", runs, tc.wantRun)
				}
			})
		}
	}
}

// An author run that hands its issue to agent review with --no-start still
// starts the reviewer, on the first entry and on every later round, and the
// timeline says why (CHE-12090).
func TestNoStartAuthorHandoffToAgentReviewStartsTheReviewer(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	reviewer := reviewerAgent(t, "codex", "gpt-5.5")
	c := newFixedAgentReviewCase(t, author, reviewer)
	issueID := c.issue(t, author)
	var authorRuntime string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, author).Scan(&authorRuntime)

	for round := 1; round <= 2; round++ {
		taskID := dbfx.Task(t, author, testutil.Cols{
			"issue_id": issueID, "runtime_id": authorRuntime, "status": "running", "workflow_step": "in_progress",
			"originator_user_id": testUserID, "accountable_user_id": testUserID,
		})
		headers := map[string]string{"X-Actor-Source": "task_token", "X-Agent-ID": author, "X-Task-ID": taskID}
		issueWriters[0].write(t, issueID, map[string]any{"status": statusAgentReview, "suppress_run": true}, headers).Want(http.StatusOK)

		if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != reviewer {
			t.Fatalf("round %d: issue = (%s, %s, %s), want agent_review assigned to %s", round, status, typ, id, reviewer)
		}
		if steps := pendingStepRuns(t, issueID, reviewer); len(steps) != 1 || steps[0] != statusAgentReview {
			t.Fatalf("round %d: reviewer runs = %v, want one agent_review run", round, steps)
		}
		var run, reason string
		dbfx.QueryRow(t, `SELECT COALESCE(details->>'handoff_run', ''), COALESCE(details->>'handoff_run_reason', '') FROM activity_log
			WHERE issue_id = $1 AND action = 'status_changed' AND details->>'to' = $2 ORDER BY created_at DESC, id DESC LIMIT 1`,
			issueID, statusAgentReview).Scan(&run, &reason)
		if run != "true" || reason != handoffRunReasonTargetDiffers {
			t.Fatalf("round %d: handoff_run = %q, handoff_run_reason = %q; want true, %q", round, run, reason, handoffRunReasonTargetDiffers)
		}

		// The reviewer answers and sends the issue back to its author.
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE issue_id = $1`, issueID)
		dbfx.Exec(t, `UPDATE issue SET status = 'in_progress', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, author)
	}
}

// A --no-start that a handoff honours is recorded on the move, so an issue
// idle in a handed-off step shows why no run started (CHE-12090).
func TestNoStartRecordsTheSuppressedHandoffRun(t *testing.T) {
	seedTestCatalog(t)
	handlerID := seededReadyAgentID(t)
	projectID := createWorkflowTestProject(t, "No-start record project "+workflowTestSuffix())
	setColumnHandoff(t, projectID, "in_review", handToAgent(handlerID, "Review it.")).Want(http.StatusOK)
	issueID := dbfx.Issue(t, "no-start record", testutil.Cols{"project_id": projectID, "status": "in_progress"})

	issueWriters[0].write(t, issueID, map[string]any{"status": "in_review", "suppress_run": true}, nil).Want(http.StatusOK)

	var run, reason string
	dbfx.QueryRow(t, `SELECT COALESCE(details->>'handoff_run', ''), COALESCE(details->>'handoff_run_reason', '') FROM activity_log
		WHERE issue_id = $1 AND action = 'status_changed' AND details->>'to' = 'in_review' ORDER BY created_at DESC, id DESC LIMIT 1`,
		issueID).Scan(&run, &reason)
	if run != "false" || reason != handoffRunReasonSuppressed {
		t.Fatalf("handoff_run = %q, handoff_run_reason = %q; want false, %q", run, reason, handoffRunReasonSuppressed)
	}
}
