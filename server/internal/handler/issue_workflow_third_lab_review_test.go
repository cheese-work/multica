package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

var (
	thirdLabGoogleCommit = reviewindependence.PRCommit{
		SHA:            "9876543210fedcba",
		AuthorEmail:    "gemini@vendor-c.example",
		CommitterEmail: "noreply@github.com",
	}
	thirdLabReviewIndependenceSetting = map[string]any{
		"review_independence": map[string]any{
			"attribute": "lab",
			"rule":      reviewindependence.Rule,
			"agent_values": map[string]any{
				"claude/*": "anthropic",
				"codex/*":  "openai",
				"gemini/*": "google",
			},
			"commit_identities": map[string]any{
				"vendor-a.example":       "anthropic",
				"codex@vendor-b.example": "openai",
				"vendor-c.example":       "google",
			},
		},
	}
)

type thirdLabCase struct {
	projectID       string
	anthropicAuthor string
	openaiAuthor    string
	googleAuthor    string
	anthropicRev    string
	openaiRev       string
	googleRev       string
	blockedOwner    string
}

// newThirdLabCase mirrors a 3-lab workspace whose per-type capability_routing
// entries each list only two labs (fix/default: Google+Anthropic; chore:
// OpenAI+Anthropic), so a stacked 2-lab head requires cross-entry 3rd-lab
// fallback.
func newThirdLabCase(t *testing.T, withCommitSetting, withBlockedHandoff bool, fixedAgentReview func(c thirdLabCase) string) thirdLabCase {
	t.Helper()
	seedTestCatalog(t)
	createTestCustomStatus(t, statusAgentReview, "started")

	c := thirdLabCase{
		anthropicAuthor: reviewerAgent(t, "claude", "claude-sonnet-5-5"),
		openaiAuthor:    reviewerAgent(t, "codex", "gpt-5.5"),
		googleAuthor:    reviewerAgent(t, "gemini", "gemini-3"),
		anthropicRev:    reviewerAgent(t, "claude", "claude-sonnet-5-5"),
		openaiRev:       reviewerAgent(t, "codex", "gpt-5.5"),
		googleRev:       reviewerAgent(t, "gemini", "gemini-3"),
		blockedOwner:    reviewerAgent(t, "codex", "gpt-5.5"),
	}
	settings := map[string]any{
		"capability_routing": map[string]any{
			"default": map[string]any{"author": c.openaiAuthor, "reviewers": []string{c.googleRev, c.anthropicRev}},
			"fix":     map[string]any{"author": c.openaiAuthor, "reviewers": []string{c.googleRev, c.anthropicRev}},
			"chore":   map[string]any{"author": c.googleAuthor, "reviewers": []string{c.openaiRev, c.anthropicRev}},
		},
	}
	if withCommitSetting {
		for k, v := range thirdLabReviewIndependenceSetting {
			settings[k] = v
		}
	}
	setWorkspaceSettings(t, mustJSON(t, settings))

	c.projectID = createWorkflowTestProject(t, "Third-lab routing "+workflowTestSuffix())
	setColumnHandoff(t, c.projectID, "in_review", map[string]any{
		"handler": map[string]any{"type": "reviewer"}, "instructions": "Review the PR.",
	}).Want(http.StatusOK)
	if fixedAgentReview != nil {
		setColumnHandoff(t, c.projectID, statusAgentReview, handToAgent(fixedAgentReview(c), "Review the changes.")).Want(http.StatusOK)
	}
	if withBlockedHandoff {
		setColumnHandoff(t, c.projectID, "blocked", handToAgent(c.blockedOwner, "Resolve blocker.")).Want(http.StatusOK)
	}
	return c
}

func (c thirdLabCase) issue(t *testing.T, title string, authors ...string) string {
	t.Helper()
	issueID := dbfx.Issue(t, title+" "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "in_progress"})
	for _, agentID := range authors {
		var runtimeID, model string
		dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, agentID).Scan(&runtimeID, &model)
		dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": model})
	}
	return issueID
}

func TestThirdLabReviewer_UnreachableReviewersReturnConflict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		authors func(thirdLabCase) []string
		archive func(thirdLabCase) []string
	}{
		{"all unreachable", func(c thirdLabCase) []string { return []string{c.openaiAuthor} }, func(c thirdLabCase) []string { return []string{c.openaiRev, c.anthropicRev, c.googleRev} }},
		{"remaining lab unreachable", func(c thirdLabCase) []string { return []string{c.openaiAuthor, c.anthropicAuthor} }, func(c thirdLabCase) []string { return []string{c.googleRev} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newThirdLabCase(t, false, true, func(c thirdLabCase) string { return c.openaiRev })
			issueID := c.issue(t, "fix(router): unreachable reviewers", tc.authors(c)...)
			for _, id := range tc.archive(c) {
				dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, id)
			}
			updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusConflict)
			if status, _, _ := issueStatusAndAssignee(t, issueID); status != "in_progress" {
				t.Fatalf("status = %q, want in_progress", status)
			}
		})
	}
}

// CHE-11315: when a stacked/merged PR head combines commits from two labs,
// review routing automatically dispatches an eligible reviewer from the 3rd lab
// across capability_routing entries instead of refusing or stalling in blocked.
func TestThirdLabReviewer_StackedTwoLabPRHeadsRouteToRemainingLab(t *testing.T) {
	cases := []struct {
		name      string
		title     string
		commits   []reviewindependence.PRCommit
		fixedPick func(thirdLabCase) string
		wantRev   func(thirdLabCase) string
	}{
		{
			name:      "anthropic+openai stacked head routes to google",
			title:     "chore(gate): merged stacked PR",
			commits:   []reviewindependence.PRCommit{anthropicCommit, openaiCommit},
			fixedPick: func(c thirdLabCase) string { return c.openaiRev },
			wantRev:   func(c thirdLabCase) string { return c.googleRev },
		},
		{
			name:      "google+openai stacked head routes to anthropic",
			title:     "fix(router): merged stacked PR",
			commits:   []reviewindependence.PRCommit{thirdLabGoogleCommit, openaiCommit},
			fixedPick: func(c thirdLabCase) string { return c.googleRev },
			wantRev:   func(c thirdLabCase) string { return c.anthropicRev },
		},
		{
			name:      "google+anthropic stacked head routes to openai",
			title:     "fix(router): merged stacked PR",
			commits:   []reviewindependence.PRCommit{thirdLabGoogleCommit, anthropicCommit},
			fixedPick: func(c thirdLabCase) string { return c.anthropicRev },
			wantRev:   func(c thirdLabCase) string { return c.openaiRev },
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newThirdLabCase(t, true, true, tc.fixedPick)
			issueID := c.issue(t, tc.title)
			linkCommitPR(t, issueID, 113150+i, tc.commits, nil)

			// Preview and write must agree on the 3rd-lab reviewer.
			var preview WorkflowHandoffPreviewResponse
			req := withURLParam(newRequest("GET", "/api/issues/"+issueID+"/workflow-handoff?status="+statusAgentReview, nil), "id", issueID)
			testutil.Call(t, testHandler.PreviewWorkflowHandoff, req).Want(http.StatusOK).JSON(&preview)
			if !preview.Handoff || preview.ToStatus != statusAgentReview || preview.HandlerID != tc.wantRev(c) {
				t.Fatalf("preview = %+v, want status=%s handler=%s", preview, statusAgentReview, tc.wantRev(c))
			}

			updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
			if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != tc.wantRev(c) {
				t.Fatalf("issue = (%s, %s, %s), want (%s, agent, %s)", status, typ, id, statusAgentReview, tc.wantRev(c))
			}
		})
	}
}

// CHE-11315: cross-entry 3rd-lab fallback also works under run-based authorship
// (without review_independence setting) for both reviewer and fixed-agent steps.
func TestThirdLabReviewer_TwoLabRunAuthorshipRoutesToThirdLab(t *testing.T) {
	cases := []struct {
		name      string
		title     string
		target    string
		authors   func(thirdLabCase) []string
		fixedPick func(thirdLabCase) string
		wantRev   func(thirdLabCase) string
	}{
		{
			name:    "reviewer step anthropic+openai -> google",
			title:   "chore(sync): two-lab runs",
			target:  "in_review",
			authors: func(c thirdLabCase) []string { return []string{c.anthropicAuthor, c.openaiAuthor} },
			wantRev: func(c thirdLabCase) string { return c.googleRev },
		},
		{
			name:    "reviewer step google+anthropic -> openai",
			title:   "fix(sync): two-lab runs",
			target:  "in_review",
			authors: func(c thirdLabCase) []string { return []string{c.googleAuthor, c.anthropicAuthor} },
			wantRev: func(c thirdLabCase) string { return c.openaiRev },
		},
		{
			name:      "fixed agent_review google+openai -> anthropic",
			title:     "fix(sync): two-lab runs",
			target:    statusAgentReview,
			authors:   func(c thirdLabCase) []string { return []string{c.googleAuthor, c.openaiAuthor} },
			fixedPick: func(c thirdLabCase) string { return c.openaiRev },
			wantRev:   func(c thirdLabCase) string { return c.anthropicRev },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newThirdLabCase(t, false, true, tc.fixedPick)
			issueID := c.issue(t, tc.title, tc.authors(c)...)
			updateIssueForTest(t, issueID, map[string]any{"status": tc.target}).Want(http.StatusOK)
			if status, typ, id := issueStatusAndAssignee(t, issueID); status != tc.target || typ != "agent" || id != tc.wantRev(c) {
				t.Fatalf("issue = (%s, %s, %s), want (%s, agent, %s)", status, typ, id, tc.target, tc.wantRev(c))
			}
		})
	}
}

// CHE-11315: cross-entry fallback skips a 3rd-lab reviewer whose agent_role_scope
// excludes code review (e.g. a plan-only reviewer) and picks the eligible one.
func TestThirdLabReviewer_CrossEntryFallbackRespectsAgentRoleScope(t *testing.T) {
	seedTestCatalog(t)
	anthropicAuthor := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	googleAuthor := reviewerAgent(t, "gemini", "gemini-3")
	googleRev := reviewerAgent(t, "gemini", "gemini-3")
	anthropicRev := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	planOnlyOpenAI := reviewerAgent(t, "codex", "gpt-5.5")
	codeOpenAI := reviewerAgent(t, "codex", "gpt-5.5")

	setWorkspaceSettings(t, mustJSON(t, map[string]any{
		"capability_routing": map[string]any{
			"fix":  map[string]any{"author": anthropicAuthor, "reviewers": []string{googleRev, anthropicRev}},
			"plan": map[string]any{"author": anthropicAuthor, "reviewers": []string{planOnlyOpenAI}},
			"test": map[string]any{"author": googleAuthor, "reviewers": []string{codeOpenAI}},
		},
		"agent_role_scope": map[string]any{
			"agents": map[string]any{
				planOnlyOpenAI: []string{"plan", "plan_review"},
			},
		},
	}))

	projectID := createWorkflowTestProject(t, "Third-lab scope "+workflowTestSuffix())
	setColumnHandoff(t, projectID, "in_review", map[string]any{
		"handler": map[string]any{"type": "reviewer"}, "instructions": "Review the PR.",
	}).Want(http.StatusOK)

	issueID := dbfx.Issue(t, "fix(scope): cross-entry reviewer "+workflowTestSuffix(), testutil.Cols{"project_id": projectID, "status": "in_progress"})
	for _, agentID := range []string{anthropicAuthor, googleAuthor} {
		var runtimeID, model string
		dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, agentID).Scan(&runtimeID, &model)
		dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": model})
	}

	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_review" || typ != "agent" || id != codeOpenAI {
		t.Fatalf("issue = (%s, %s, %s), want code-review OpenAI reviewer %s (not plan-only %s)", status, typ, id, codeOpenAI, planOnlyOpenAI)
	}
}

// CHE-11315: when all 3 labs authored the PR head (0 eligible labs remain), a
// workflow with a configured blocked handler fails closed to blocked with
// explicit provider-diversity evidence (and no passive comment wakeup), while
// re-entering from blocked or a workflow without a blocked handler returns 409.
func TestThirdLabReviewer_ThreeLabExhaustionFailsClosed(t *testing.T) {
	allThree := []reviewindependence.PRCommit{anthropicCommit, openaiCommit, thirdLabGoogleCommit}

	t.Run("default lab resolver refuses a member handoff with three author labs", func(t *testing.T) {
		c := newThirdLabCase(t, false, true, func(c thirdLabCase) string { return c.openaiRev })
		issueID := c.issue(t, "fix(router): three-lab runs", c.anthropicAuthor, c.openaiAuthor, c.googleAuthor)
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}),
			issueID, "in_progress", "all_labs_contributed")
	})

	t.Run("workflow with blocked handler transitions explicitly to blocked", func(t *testing.T) {
		c := newThirdLabCase(t, true, true, func(c thirdLabCase) string { return c.openaiRev })
		issueID := c.issue(t, "fix(router): three-lab stacked head")
		linkCommitPR(t, issueID, 113159, allThree, nil)

		var preview WorkflowHandoffPreviewResponse
		req := withURLParam(newRequest("GET", "/api/issues/"+issueID+"/workflow-handoff?status="+statusAgentReview, nil), "id", issueID)
		testutil.Call(t, testHandler.PreviewWorkflowHandoff, req).Want(http.StatusOK).JSON(&preview)
		if !preview.Handoff || preview.ToStatus != "blocked" || preview.HandlerID != c.blockedOwner {
			t.Fatalf("preview = %+v, want blocked handed to %s", preview, c.blockedOwner)
		}
		if !strings.Contains(preview.Brief, reviewGateDiversityNotSatisfiable) {
			t.Fatalf("preview brief = %q, want %q", preview.Brief, reviewGateDiversityNotSatisfiable)
		}

		updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
		if status, typ, id := issueStatusAndAssignee(t, issueID); status != "blocked" || typ != "agent" || id != c.blockedOwner {
			t.Fatalf("issue = (%s, %s, %s), want (blocked, agent, %s)", status, typ, id, c.blockedOwner)
		}

		var reason, message, authorValues string
		if err := testPool.QueryRow(t.Context(), `SELECT details->>'reason', details->>'message', details->>'author_values'
			FROM activity_log WHERE issue_id = $1 AND action = 'review_provider_diversity_blocked'`, issueID).
			Scan(&reason, &message, &authorValues); err != nil {
			t.Fatalf("load review_provider_diversity_blocked activity: %v", err)
		}
		if reason != reviewGateDiversityNotSatisfiable || !strings.Contains(message, reviewGateDiversityNotSatisfiable) {
			t.Fatalf("activity = (reason=%q, message=%q), want %q", reason, message, reviewGateDiversityNotSatisfiable)
		}
		for _, lab := range []string{"anthropic", "google", "openai"} {
			if !strings.Contains(authorValues, lab) {
				t.Fatalf("author_values = %q, want %q", authorValues, lab)
			}
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, issueID, c.blockedOwner); n != 1 {
			t.Fatalf("queued blocked-handler runs = %d, want 1", n)
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup WHERE issue_id = $1 AND 'comment.created' = ANY(event_types)`, issueID); n != 0 {
			t.Fatalf("comment.created wakeups = %d, want 0 (never arm a passive comment wakeup)", n)
		}

		// Retrying agent_review while already blocked fails closed with 409.
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE issue_id = $1 AND status = 'queued'`, issueID)
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}),
			issueID, "blocked", reviewGateDiversityNotSatisfiable, "anthropic", "google", "openai")
	})

	t.Run("agent handoff records the PR provider diversity reason", func(t *testing.T) {
		c := newThirdLabCase(t, true, true, func(c thirdLabCase) string { return c.openaiRev })
		issueID := c.issue(t, "fix(router): agent three-lab head")
		linkCommitPR(t, issueID, 113162, allThree, nil)
		var runtimeID, model string
		dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, c.openaiAuthor).Scan(&runtimeID, &model)
		taskID := dbfx.Task(t, c.openaiAuthor, testutil.Cols{
			"issue_id": issueID, "runtime_id": runtimeID, "status": "running", "workflow_step": "in_progress", "applied_model": model,
			"originator_user_id": testUserID, "accountable_user_id": testUserID, "originator_source": "trigger_owner",
		})
		agentUpdateIssue(t, issueID, c.openaiAuthor, taskID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
		if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
			t.Fatalf("status = %q, want blocked", status)
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'review_provider_diversity_blocked'`, issueID); n != 1 {
			t.Fatalf("provider diversity activity rows = %d, want 1", n)
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'review_all_labs_contributed'`, issueID); n != 0 {
			t.Fatalf("all labs activity rows = %d, want 0", n)
		}
	})

	// CHE-12491: with waiting_on_guard=block, the recovery into blocked is the
	// workflow's choice. The agent asked for agent_review, which takes no
	// --waiting-on, so the guard must not refuse the move for naming no one.
	t.Run("agent handoff to agent_review recovered into blocked passes the waiting-on guard", func(t *testing.T) {
		c := newThirdLabCase(t, true, true, func(c thirdLabCase) string { return c.openaiRev })
		setWaitingOnMode(t, "block") // after newThirdLabCase, which replaces the workspace settings
		issueID := c.issue(t, "fix(router): agent three-lab head waiting guard")
		linkCommitPR(t, issueID, 113163, allThree, nil)
		var runtimeID, model string
		dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, c.openaiAuthor).Scan(&runtimeID, &model)
		taskID := dbfx.Task(t, c.openaiAuthor, testutil.Cols{
			"issue_id": issueID, "runtime_id": runtimeID, "status": "running", "workflow_step": "in_progress", "applied_model": model,
			"originator_user_id": testUserID, "accountable_user_id": testUserID, "originator_source": "trigger_owner",
		})
		agentUpdateIssue(t, issueID, c.openaiAuthor, taskID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
		if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
			t.Fatalf("status = %q, want blocked", status)
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM ask_guard_event WHERE issue_id = $1 AND operation_kind = 'waiting_move'`, issueID); n != 0 {
			t.Fatalf("waiting_move guard hits = %d, want 0 for a workflow-chosen status", n)
		}
	})

	t.Run("workflow edge advance on 3-lab head moves to blocked instead of retry-looping", func(t *testing.T) {
		c := newThirdLabCase(t, true, true, func(c thirdLabCase) string { return c.openaiRev })
		issueID := c.issue(t, "fix(router): three-lab edge advance")
		linkCommitPR(t, issueID, 113161, allThree, nil)

		issueUUID, err := util.ParseUUID(issueID)
		if err != nil {
			t.Fatalf("parse issue id: %v", err)
		}
		issue, err := testHandler.Queries.GetIssue(t.Context(), issueUUID)
		if err != nil {
			t.Fatalf("load issue: %v", err)
		}
		moved, _ := testHandler.moveIssueOnEdge(t.Context(), issue, statusAgentReview, "workflow_edge", map[string]any{"guard": "pr.checks_green"}, true)
		if !moved {
			t.Fatal("moveIssueOnEdge returned moved=false, want explicit transition to blocked")
		}
		if status, typ, id := issueStatusAndAssignee(t, issueID); status != "blocked" || typ != "agent" || id != c.blockedOwner {
			t.Fatalf("issue = (%s, %s, %s), want (blocked, agent, %s)", status, typ, id, c.blockedOwner)
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'review_provider_diversity_blocked'`, issueID); n != 1 {
			t.Fatalf("review_provider_diversity_blocked rows = %d, want 1", n)
		}
	})

	t.Run("workflow without blocked handler returns 409 naming provider diversity", func(t *testing.T) {
		c := newThirdLabCase(t, true, false, func(c thirdLabCase) string { return c.openaiRev })
		issueID := c.issue(t, "fix(router): three-lab stacked head no blocked")
		linkCommitPR(t, issueID, 113160, allThree, nil)

		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}),
			issueID, "in_progress", reviewGateDiversityNotSatisfiable, "anthropic", "google", "openai")
	})
}

// CHE-12491: when a 3rd-lab reviewer task at agent_review hits a provider 429
// and spawns a held retry child, the retry must inherit the reviewer
// workflow_role row. Otherwise ListIssueAuthorTasks treats that retry as an
// active-round author of the 3rd lab, causing the next agent_review handoff
// under waiting_on_guard=block to think all 3 labs contributed (redirecting to
// blocked or failing with 422) instead of handing back to the 3rd-lab reviewer.
func TestThirdLabReviewer_HeldReviewerRetryPreservesCrossLabHandoff(t *testing.T) {
	c := newThirdLabCase(t, false, true, nil)
	setColumnHandoff(t, c.projectID, statusAgentReview, map[string]any{
		"handler": map[string]any{"type": "reviewer"}, "instructions": "Review the changes.",
	}).Want(http.StatusOK)
	setColumnHandoff(t, c.projectID, "in_progress", handToAgent(c.openaiAuthor, "Continue work.")).Want(http.StatusOK)
	setWaitingOnMode(t, "block") // after newThirdLabCase, which replaces the workspace settings

	issueID := c.issue(t, "fix(router): held reviewer retry preserves handoff", c.openaiAuthor, c.googleAuthor)
	var openaiRuntimeID, openaiModel string
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, c.openaiAuthor).Scan(&openaiRuntimeID, &openaiModel)
	authorTask1 := dbfx.Task(t, c.openaiAuthor, testutil.Cols{
		"issue_id": issueID, "runtime_id": openaiRuntimeID, "status": "running", "workflow_step": "in_progress", "applied_model": openaiModel,
		"originator_user_id": testUserID, "accountable_user_id": testUserID, "originator_source": "trigger_owner",
	})

	// 1. Initial handoff to agent_review routes cleanly to the 3rd-lab reviewer (Anthropic).
	agentUpdateIssue(t, issueID, c.openaiAuthor, authorTask1, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != c.anthropicRev {
		t.Fatalf("after 1st handoff = (%s, %s, %s), want (%s, agent, %s)", status, typ, id, statusAgentReview, c.anthropicRev)
	}

	// 2. The reviewer run fails with 429, creating a held provider retry child.
	var revTaskID string
	dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, issueID, c.anthropicRev).Scan(&revTaskID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now(), max_attempts = 2 WHERE id = $1`, revTaskID)
	if _, err := testHandler.TaskService.FailTask(t.Context(), parseUUID(revTaskID), "rate limited 429", "", "", "", "agent_error.provider_capacity_or_rate_limit", false, "", ""); err != nil {
		t.Fatalf("FailTask 429: %v", err)
	}
	var retryTaskID string
	dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE parent_task_id = $1 OR retry_of_task_id = $1`, revTaskID).Scan(&retryTaskID)
	t.Cleanup(func() {
		dbfx.Exec(t, `DELETE FROM provider_failure_recovery WHERE failed_task_id = $1 OR recovery_task_id = $2`, revTaskID, retryTaskID)
		dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1`, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'failed', completed_at = now(), failure_reason = 'timeout' WHERE id = $1`, retryTaskID)

	// 3. The issue returns via blocked -> in_progress (keeping the active candidate round)
	// and the OpenAI author resubmits to agent_review without --waiting-on.
	updateIssueForTest(t, issueID, map[string]any{"status": "blocked", "waiting_on": "none"}).Want(http.StatusOK)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	var authorTask2 string
	dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, issueID, c.openaiAuthor).Scan(&authorTask2)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, authorTask2)

	agentUpdateIssue(t, issueID, c.openaiAuthor, authorTask2, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != c.anthropicRev {
		t.Fatalf("after held-retry resubmission = (%s, %s, %s), want (%s, agent, %s)", status, typ, id, statusAgentReview, c.anthropicRev)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'review_all_labs_contributed'`, issueID); n != 0 {
		t.Fatalf("review_all_labs_contributed rows = %d, want 0", n)
	}
}
