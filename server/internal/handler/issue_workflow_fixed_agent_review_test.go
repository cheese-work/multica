package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestCancelledAuthorTaskEvidence(t *testing.T) {
	author := reviewerAgent(t, "codex", "gpt-5.5")
	reviewer := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	unknown := reviewerAgent(t, "antigravity", "")
	c := newFixedAgentReviewCase(t, author, reviewer)
	issueID := c.issue(t, author)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, unknown).Scan(&runtimeID)
	unstarted := dbfx.Task(t, unknown, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "cancelled"})
	dispatched := dbfx.Task(t, unknown, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "cancelled", "dispatched_at": time.Now()})
	started := dbfx.Task(t, unknown, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "cancelled", "started_at": time.Now()})
	got := authorTaskIDs(issueAuthorsForTest(t, issueID, nil))
	// CHE-12738: a cancelled run with no started_at never launched the agent,
	// dispatched or not, so only the started run is author evidence.
	if got[unstarted] || got[dispatched] || !got[started] {
		t.Fatalf("authors = %v; unstarted and dispatched-but-unstarted must be excluded and started retained", got)
	}
	// Remove only the known author-evidence row before testing the guard.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', applied_model = 'gpt-5.5', runtime_id = (SELECT runtime_id FROM agent WHERE id = $2) WHERE id = $1`, started, author)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != reviewer {
		t.Fatalf("issue = (%s, %s, %s), want agent_review assigned to %s", status, typ, id, reviewer)
	}
}

func TestCancelledUnstartedTaskWithLinkedBranchCountsAsAuthor(t *testing.T) {
	author := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author)
	issueID := c.issue(t)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, author).Scan(&runtimeID)
	const branch = "agent/cancelled-linked-branch"
	task := dbfx.Task(t, author, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "cancelled", "branch_name": branch})
	var prID string
	dbfx.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, branch, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'multica-ai', 'multica', 991661, 'linked branch', 'open', 'https://example.test/pr', $2, now() + interval '1 hour', now()) RETURNING id::text`, testWorkspaceID, branch).Scan(&prID)
	dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1::uuid`, prID)
	dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1::uuid`, prID)
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2::uuid)`, issueID, prID)
	if got := authorTaskIDs(issueAuthorsForTest(t, issueID, nil)); !got[task] {
		t.Fatalf("linked branch task %s missing from authors %v", task, got)
	}
}

func newFixedAgentReviewCase(t *testing.T, author, fixed string, reviewers ...string) reviewerCase {
	t.Helper()
	createTestCustomStatus(t, statusAgentReview, "started")
	c := newReviewerCase(t, author, reviewers...)
	setColumnHandoff(t, c.projectID, statusAgentReview, handToAgent(fixed, "Review the changes.")).Want(http.StatusOK)
	return c
}

func TestFixedAgentReviewHandlerKeepsEligibleTarget(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	fixed := reviewerAgent(t, "codex", "gpt-5.5")
	fallback := reviewerAgent(t, "gemini", "gemini-3")
	c := newFixedAgentReviewCase(t, author, fixed, fallback)
	issueID := c.issue(t, author)

	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != fixed {
		t.Fatalf("issue = (%s, %s, %s), want fixed independent reviewer %s", status, typ, id, fixed)
	}
}

func TestFixedAgentReviewHandlerFallsBackForAuthorAndSameLabTargets(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	fallback := reviewerAgent(t, "gemini", "gemini-3")
	for name, fixed := range map[string]string{"prior author": author, "same lab": sameLab} {
		t.Run(name, func(t *testing.T) {
			c := newFixedAgentReviewCase(t, author, fixed, sameLab, fallback)
			issueID := c.issue(t, author)
			var preview WorkflowHandoffPreviewResponse
			req := withURLParam(newRequest("GET", "/api/issues/"+issueID+"/workflow-handoff?status="+statusAgentReview, nil), "id", issueID)
			testutil.Call(t, testHandler.PreviewWorkflowHandoff, req).Want(http.StatusOK).JSON(&preview)
			if !preview.Handoff || preview.HandlerID != fallback {
				t.Fatalf("preview = %+v, want the eligible configured reviewer %s", preview, fallback)
			}
			if status, _, _ := issueStatusAndAssignee(t, issueID); status != "in_progress" {
				t.Fatalf("preview moved issue to %q", status)
			}
			updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
			if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != fallback {
				t.Fatalf("issue = (%s, %s, %s), want fallback reviewer %s", status, typ, id, fallback)
			}
		})
	}
}

func TestFixedAgentReviewHandlerArchivedTargetFallsBack(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	fixed := reviewerAgent(t, "codex", "gpt-5.5")
	fallback := reviewerAgent(t, "gemini", "gemini-3")
	c := newFixedAgentReviewCase(t, author, fixed, fallback)
	issueID := c.issue(t, author)
	dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, fixed)

	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != fallback {
		t.Fatalf("issue = (%s, %s, %s), want reachable fallback reviewer %s", status, typ, id, fallback)
	}
}

func TestFixedAgentReviewHandlerUnreachableTargetFallsBack(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	fixed := reviewerAgent(t, "codex", "gpt-5.5")
	fallback := reviewerAgent(t, "gemini", "gemini-3")
	c := newFixedAgentReviewCase(t, author, fixed, fallback)
	issueID := c.issue(t, author)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, fixed).Scan(&runtimeID)
	dbfx.Exec(t, `UPDATE agent_runtime SET status = 'offline', last_seen_at = now() - interval '10 minutes' WHERE id = $1`, runtimeID)

	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != fallback {
		t.Fatalf("issue = (%s, %s, %s), want reachable fallback reviewer %s", status, typ, id, fallback)
	}
}

func TestFixedAgentReviewHandlerExplicitAndStickyChoicesFailClosed(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	fallback := reviewerAgent(t, "codex", "gpt-5.5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := newFixedAgentReviewCase(t, author, sameLab, fallback)

	t.Run("explicit override", func(t *testing.T) {
		issueID := c.issue(t, author)
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
			"status": statusAgentReview, "handoff_assignee": overrideTo(sameLab),
		}), issueID, "in_progress", "anthropic")
	})
	t.Run("sticky choice", func(t *testing.T) {
		issueID := c.issue(t, author)
		dbfx.Exec(t, `INSERT INTO issue_step_assignee (issue_id, status_key, workspace_id, assignee_type, assignee_id, set_by_type, set_by_id)
			VALUES ($1, $2, $3, 'agent', $4, 'member', $5)`, issueID, statusAgentReview, testWorkspaceID, sameLab, testUserID)
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}), issueID, "in_progress", "anthropic")
	})
}

func TestFixedAgentReviewHandlerNoEligibleFallbackRefusesWithReason(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := newFixedAgentReviewCase(t, author, author, sameLab)
	issueID := c.issue(t, author)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}), issueID, "in_progress", "blocker", "anthropic")
}
