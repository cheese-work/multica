package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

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
