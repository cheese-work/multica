package handler

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CHE-11873: when an in-flight run completes and the issue's status has
// transitioned past a queued or deferred duplicate task's workflow_step, the
// completion transaction must atomically cancel those superseded tasks for the
// same (issue, agent) with failure_reason = "superseded_by_completed_step",
// while preserving:
//   - newer human comments arriving after the transition or completion,
//   - different-agent handoff runs (e.g. agent_review reviewer),
//   - same-step follow-up runs when the issue did not transition.
func TestCompleteTaskCancelsSupersededQueuedAndDeferredRuns_CHE11873(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	t.Run("cancels queued and deferred duplicates on advance to agent_review and preserves reviewer run", func(t *testing.T) {
		authorAgent := reviewerAgent(t, "claude", "claude-sonnet-5-5")
		reviewer := reviewerAgent(t, "codex", "gpt-5.5")
		c := newFixedAgentReviewCase(t, authorAgent, reviewer, reviewer)

		var runtimeID string
		dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, authorAgent).Scan(&runtimeID)
		dbfx.Exec(t, `UPDATE agent SET permission_mode = 'public_to' WHERE id IN ($1, $2)`, authorAgent, reviewer)
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, authorAgent, testWorkspaceID)
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, reviewer, testWorkspaceID)

		issueID := dbfx.Issue(t, "feat(queue): che11873 advance issue "+workflowTestSuffix(), testutil.Cols{
			"project_id": c.projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"originator_user_id": testUserID, "accountable_user_id": testUserID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '2 minutes'"),
		})
		queuedDupID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "queued", "workflow_step": "in_progress",
		})
		deferredDupID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "deferred", "workflow_step": "in_progress",
			"fire_at": testutil.Raw("now() + interval '5 minutes'"),
		})

		var mu sync.Mutex
		listening := true
		cancelledReasons := map[string]string{}
		testHandler.Bus.Subscribe(protocol.EventTaskCancelled, func(e events.Event) {
			mu.Lock()
			defer mu.Unlock()
			if !listening {
				return
			}
			if payload, ok := e.Payload.(map[string]any); ok {
				if reason, ok := payload["failure_reason"].(string); ok {
					cancelledReasons[e.TaskID] = reason
					return
				}
			}
			cancelledReasons[e.TaskID] = ""
		})
		t.Cleanup(func() {
			mu.Lock()
			listening = false
			mu.Unlock()
		})

		// Author transitions the issue to agent_review, triggering reviewer.
		agentUpdateIssue(t, issueID, authorAgent, runningID, map[string]any{"status": "agent_review"}).Want(http.StatusOK)

		var reviewerTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, reviewer).Scan(&reviewerTaskID); err != nil {
			t.Fatalf("expected queued reviewer handoff task: %v", err)
		}

		// Author run completes.
		if w := completeTaskViaHandler(t, runningID, "ready for review"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		// (a) Both queued and deferred duplicates for authorAgent must be cancelled with clear reason.
		for _, dupID := range []string{queuedDupID, deferredDupID} {
			var status, reason, cancelledByType string
			if err := testPool.QueryRow(context.Background(), `
				SELECT status, COALESCE(failure_reason, ''), COALESCE(cancelled_by_type, '')
				FROM agent_task_queue WHERE id = $1
			`, dupID).Scan(&status, &reason, &cancelledByType); err != nil {
				t.Fatalf("query duplicate task %s: %v", dupID, err)
			}
			if status != "cancelled" {
				t.Fatalf("duplicate task %s status = %q, want cancelled", dupID, status)
			}
			if reason != "superseded_by_completed_step" {
				t.Fatalf("duplicate task %s failure_reason = %q, want superseded_by_completed_step", dupID, reason)
			}
			if cancelledByType != "system" {
				t.Fatalf("duplicate task %s cancelled_by_type = %q, want system", dupID, cancelledByType)
			}
			mu.Lock()
			gotEventReason, ok := cancelledReasons[dupID]
			mu.Unlock()
			if !ok || gotEventReason != "superseded_by_completed_step" {
				t.Fatalf("EventTaskCancelled for %s = (%v, %q), want (true, superseded_by_completed_step)", dupID, ok, gotEventReason)
			}
		}

		// (c) Different-agent reviewer handoff task must remain queued.
		if got := taskStatus(t, reviewerTaskID); got != "queued" {
			t.Fatalf("reviewer task %s status = %q, want queued", reviewerTaskID, got)
		}
	})

	t.Run("preserves new human comments arriving after transition and after completion", func(t *testing.T) {
		seedTestCatalog(t)
		runtimeID := dbfx.Runtime(t, "che11873 comment runtime")
		authorAgent := dbfx.Agent(t, "che11873 comment author", runtimeID, testutil.Cols{
			"visibility": "workspace", "permission_mode": "public_to",
			"max_concurrent_tasks": 8,
		})
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, authorAgent, testWorkspaceID)

		projectID := deliveryProject(t, "che11873 comment project", authorAgent)
		issueID := dbfx.Issue(t, "che11873 comment issue", testutil.Cols{
			"project_id": projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"originator_user_id": testUserID, "accountable_user_id": testUserID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '2 minutes'"),
		})
		supersededDupID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "queued", "workflow_step": "in_progress",
		})

		// Author transitions issue to in_review (human review step, no agent handoff).
		agentUpdateIssue(t, issueID, authorAgent, runningID, map[string]any{"status": "in_review"}).Want(http.StatusOK)

		// Human posts a comment mentioning authorAgent AFTER the transition to in_review (while runningID is still finishing).
		mention := "[@author](mention://agent/" + authorAgent + ")"
		postCommentID := postIssueComment(t, issueID, mention+" please also check edge case", "")

		// Author run completes.
		if w := completeTaskViaHandler(t, runningID, "moved to in_review"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		if got := taskStatus(t, supersededDupID); got != "cancelled" {
			t.Fatalf("superseded duplicate %s status = %q, want cancelled", supersededDupID, got)
		}

		var postTransitionTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND trigger_comment_id = $3 AND status = 'queued' AND workflow_step = 'in_review'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, authorAgent, postCommentID).Scan(&postTransitionTaskID); err != nil {
			t.Fatalf("expected queued post-transition comment task: %v", err)
		}
		if got := taskStatus(t, postTransitionTaskID); got != "queued" {
			t.Fatalf("post-transition human comment task %s status = %q, want queued", postTransitionTaskID, got)
		}

		// Clear the post-transition task to simulate it finishing, then post a brand-new human comment AFTER completion.
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, postTransitionTaskID)
		afterCommentID := postIssueComment(t, issueID, mention+" new human question after completion", "")

		var afterCompletionTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND trigger_comment_id = $3 AND status = 'queued'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, authorAgent, afterCommentID).Scan(&afterCompletionTaskID); err != nil {
			t.Fatalf("expected queued task for post-completion human comment: %v", err)
		}
		if got := taskStatus(t, afterCompletionTaskID); got != "queued" {
			t.Fatalf("post-completion human comment task %s status = %q, want queued", afterCompletionTaskID, got)
		}
	})

	t.Run("preserves queued follow-up when issue status did not transition", func(t *testing.T) {
		seedTestCatalog(t)
		runtimeID := dbfx.Runtime(t, "che11873 same-step runtime")
		authorAgent := dbfx.Agent(t, "che11873 same-step author", runtimeID, testutil.Cols{
			"visibility": "workspace", "permission_mode": "public_to",
			"max_concurrent_tasks": 8,
		})
		projectID := deliveryProject(t, "che11873 same-step project", authorAgent)
		issueID := dbfx.Issue(t, "che11873 same-step issue", testutil.Cols{
			"project_id": projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '1 minute'"),
		})
		sameStepFollowUpID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "queued", "workflow_step": "in_progress",
			"created_at": time.Now(),
		})

		if w := completeTaskViaHandler(t, runningID, "still in progress"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		if got := taskStatus(t, sameStepFollowUpID); got != "queued" {
			t.Fatalf("same-step follow-up %s status = %q, want queued", sameStepFollowUpID, got)
		}
	})

	t.Run("preserves human comment arriving during run before status transition", func(t *testing.T) {
		seedTestCatalog(t)
		runtimeID := dbfx.Runtime(t, "che11873 pre-transition comment runtime")
		authorAgent := dbfx.Agent(t, "che11873 pre-transition comment author", runtimeID, testutil.Cols{
			"visibility": "workspace", "permission_mode": "public_to",
			"max_concurrent_tasks": 8,
		})
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, authorAgent, testWorkspaceID)

		projectID := deliveryProject(t, "che11873 pre-transition comment project", authorAgent)
		issueID := dbfx.Issue(t, "che11873 pre-transition comment issue", testutil.Cols{
			"project_id": projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"originator_user_id": testUserID, "accountable_user_id": testUserID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '2 minutes'"),
		})

		// Human posts an @mention comment DURING the in_progress run, BEFORE the transition.
		mention := "[@author](mention://agent/" + authorAgent + ")"
		preTransitionCommentID := postIssueComment(t, issueID, mention+" question before status move", "")

		var preTransitionTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND trigger_comment_id = $3 AND status = 'queued'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, authorAgent, preTransitionCommentID).Scan(&preTransitionTaskID); err != nil {
			t.Fatalf("expected queued pre-transition comment task: %v", err)
		}

		// Author transitions issue to in_review, then completes runningID.
		agentUpdateIssue(t, issueID, authorAgent, runningID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
		if w := completeTaskViaHandler(t, runningID, "moved to in_review"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		if got := taskStatus(t, preTransitionTaskID); got != "queued" {
			t.Fatalf("pre-transition comment task %s status = %q, want queued", preTransitionTaskID, got)
		}
	})
}
