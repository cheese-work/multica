package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-7678 (step 13 of CHE-7658): the reviewer handler routes a step to the
// first reachable reviewer of the issue type's capability_routing entry whose
// lab is known and differs from every author lab. The write is refused with
// 409 review_independence, and the issue left unchanged, when none qualifies
// or when the effective assignee (override or sticky) is not independent.

type reviewerCase struct {
	projectID string
}

// reviewerAgent is a ready agent on its own runtime of the given provider and
// model. Its lab comes from the resolver (LabOf while review_independence is absent).
func reviewerAgent(t *testing.T, provider, model string) string {
	t.Helper()
	runtimeID := dbfx.Runtime(t, "reviewer runtime "+workflowTestSuffix(), testutil.Cols{"provider": provider})
	return dbfx.Agent(t, "reviewer agent "+workflowTestSuffix(), runtimeID, testutil.Cols{"model": model, "visibility": "workspace"})
}

// newReviewerCase is a project whose workflow hands in_review to the reviewer
// handler, with capability_routing for type feat naming reviewers in order.
func newReviewerCase(t *testing.T, authorAgentID string, reviewers ...string) reviewerCase {
	t.Helper()
	return newReviewerCaseWith(t, nil, authorAgentID, reviewers...)
}

// newReviewerCaseWith adds workspace settings, such as review_independence.
func newReviewerCaseWith(t *testing.T, extra map[string]any, authorAgentID string, reviewers ...string) reviewerCase {
	t.Helper()
	seedTestCatalog(t)
	settings := map[string]any{
		"capability_routing": map[string]any{"feat": map[string]any{"author": authorAgentID, "reviewers": reviewers}},
	}
	for k, v := range extra {
		settings[k] = v
	}
	setWorkspaceSettings(t, mustJSON(t, settings))
	projectID := createWorkflowTestProject(t, "Reviewer handler project "+workflowTestSuffix())
	setColumnHandoff(t, projectID, "in_review", map[string]any{
		"handler": map[string]any{"type": "reviewer"}, "instructions": "Review the PR.",
	}).Want(http.StatusOK)
	return reviewerCase{projectID: projectID}
}

// issue is an in_progress feat issue on which each author agent has run.
func (c reviewerCase) issue(t *testing.T, authors ...string) string {
	t.Helper()
	issueID := dbfx.Issue(t, "feat(workflow): reviewer routing "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "in_progress"})
	for _, agentID := range authors {
		var runtimeID, model string
		dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, agentID).Scan(&runtimeID, &model)
		dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": model})
	}
	return issueID
}

func wantReviewerRefusal(t *testing.T, resp *testutil.Response, issueID, wantStatus string, wantInBody ...string) {
	t.Helper()
	resp.Want(http.StatusConflict)
	body := resp.Body.String()
	if !strings.Contains(body, `"review_independence"`) {
		t.Fatalf("body = %s, want code review_independence", body)
	}
	for _, s := range wantInBody {
		if !strings.Contains(body, s) {
			t.Fatalf("body = %s, want it to name %q", body, s)
		}
	}
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != wantStatus {
		t.Fatalf("status = %q after the refusal, want the issue unchanged at %q", status, wantStatus)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued'`, issueID); n != 0 {
		t.Fatalf("queued runs = %d after the refusal, want 0", n)
	}
}

// An Anthropic author gets the first reviewer of another lab: the same-lab
// reviewer listed first is skipped.
func TestReviewerHandler_AnthropicAuthorGetsOpenAIReviewer(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, sameLab, openai)
	issueID := c.issue(t, author)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)

	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_review" || typ != "agent" || id != openai {
		t.Fatalf("issue = (%s, %s, %s), want in_review assigned to the OpenAI reviewer %s", status, typ, id, openai)
	}
}

// With authors from two labs the reviewer comes from a third lab; when the
// table lists none, the move is refused and names the labs.
func TestReviewerHandler_TwoAuthorLabsNeedAThirdOrRefuse(t *testing.T) {
	anthropicAuthor := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openaiAuthor := reviewerAgent(t, "codex", "gpt-5.5")
	google := reviewerAgent(t, "gemini", "gemini-3")
	anthropicReviewer := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openaiReviewer := reviewerAgent(t, "codex", "gpt-5.5")

	t.Run("a third lab is chosen", func(t *testing.T) {
		c := newReviewerCase(t, anthropicAuthor, anthropicReviewer, openaiReviewer, google)
		issueID := c.issue(t, anthropicAuthor, openaiAuthor)
		updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
		if _, _, id := issueStatusAndAssignee(t, issueID); id != google {
			t.Fatalf("assignee = %s, want the third-lab reviewer %s", id, google)
		}
	})
	t.Run("no third lab refuses", func(t *testing.T) {
		c := newReviewerCase(t, anthropicAuthor, anthropicReviewer, openaiReviewer)
		issueID := c.issue(t, anthropicAuthor, openaiAuthor)
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "anthropic", "openai")
	})
}

// A named assignee is held to the same rule as the table's pick.
func TestReviewerHandler_SameLabOverrideRefused(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := newReviewerCase(t, author, openai)
	issueID := c.issue(t, author)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
		"status": "in_review", "handoff_assignee": overrideTo(sameLab),
	}), issueID, "in_progress", "anthropic")

	// The author itself is refused the same way.
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
		"status": "in_review", "handoff_assignee": overrideTo(author),
	}), issueID, "in_progress")

	// A cross-lab override passes.
	other := reviewerAgent(t, "gemini", "gemini-3")
	updateIssueForTest(t, issueID, map[string]any{
		"status": "in_review", "handoff_assignee": overrideTo(other),
	}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issueID); id != other {
		t.Fatalf("assignee = %s, want the cross-lab override %s", id, other)
	}
}

// A reviewer whose lab is not in the registry is never independent, whether
// the table or an override names it.
func TestReviewerHandler_UnknownLabRefused(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	unknown := reviewerAgent(t, "hermes", "model-not-in-the-lab-map")
	c := newReviewerCase(t, author, unknown)

	issueID := c.issue(t, author)
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "unknown")

	openai := reviewerAgent(t, "codex", "gpt-5.5")
	c = newReviewerCase(t, author, openai)
	issueID = c.issue(t, author)
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
		"status": "in_review", "handoff_assignee": overrideTo(unknown),
	}), issueID, "in_progress", "unknown")
}

// An author whose lab is unknown cannot be shown different from the reviewer.
func TestReviewerHandler_UnknownAuthorLabRefused(t *testing.T) {
	unknownAuthor := reviewerAgent(t, "hermes", "model-not-in-the-lab-map")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, unknownAuthor, openai)
	issueID := c.issue(t, unknownAuthor)
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "unknown")
}

// A sticky assignee for the step is checked like an override.
func TestReviewerHandler_StickyAssigneeIsChecked(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := newReviewerCase(t, author, openai)
	issueID := c.issue(t, author)
	dbfx.Exec(t, `INSERT INTO issue_step_assignee (issue_id, status_key, workspace_id, assignee_type, assignee_id, set_by_type, set_by_id)
		VALUES ($1, 'in_review', $2, 'agent', $3, 'member', $4)`, issueID, testWorkspaceID, sameLab, testUserID)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "anthropic")
}

// With no capability_routing entry for the issue's type no reviewer can be
// shown independent, so the move is refused and the issue left unchanged.
func TestReviewerHandler_NoRoutingEntryRefuses(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, openai)
	setWorkspaceSettings(t, `{}`)
	issueID := c.issue(t, author)
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "no reviewer")

	// A title without a Conventional Commit type routes by the "default" entry
	// (CHE-9318); with none, the refusal names the blocker.
	untyped := dbfx.Issue(t, "reviewer routing without a type "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "in_progress"})
	wantReviewerRefusal(t, updateIssueForTest(t, untyped, map[string]any{"status": "in_review"}), untyped, "in_progress", "blocker", `no \"default\" routing entry`)
}

// A status move that names the assignee itself still enters the reviewer step:
// an author or a same-lab agent is refused, a cross-lab one is accepted.
func TestReviewerHandler_ExplicitAssigneeWithStatusIsChecked(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, openai)
	issueID := c.issue(t, author)
	_, beforeType, beforeID := issueStatusAndAssignee(t, issueID)

	for name, who := range map[string]string{"the author": author, "a same-lab agent": sameLab} {
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
			"status": "in_review", "assignee_type": "agent", "assignee_id": who,
		}), issueID, "in_progress", "anthropic")
		if _, typ, id := issueStatusAndAssignee(t, issueID); typ != beforeType || id != beforeID {
			t.Fatalf("%s: assignee = (%s, %s) after the refusal, want it unchanged (%s, %s)", name, typ, id, beforeType, beforeID)
		}
	}

	updateIssueForTest(t, issueID, map[string]any{
		"status": "in_review", "assignee_type": "agent", "assignee_id": openai,
	}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_review" || id != openai {
		t.Fatalf("issue = (%s, %s), want in_review assigned to the cross-lab reviewer %s", status, id, openai)
	}
}

// The batch endpoint skips an issue it cannot move: the same explicit-assignee
// bypass is closed there, and status and assignee stay as they were.
func TestReviewerHandler_BatchExplicitAssigneeIsChecked(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, openai)
	issueID := c.issue(t, author)
	_, beforeType, beforeID := issueStatusAndAssignee(t, issueID)

	batch := func(assignee string) {
		t.Helper()
		r := newRequest("POST", "/api/issues/batch-update?workspace_id="+testWorkspaceID, map[string]any{
			"issue_ids": []string{issueID},
			"updates":   map[string]any{"status": "in_review", "assignee_type": "agent", "assignee_id": assignee},
		})
		testutil.Call(t, testHandler.BatchUpdateIssues, r)
	}
	batch(sameLab)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || typ != beforeType || id != beforeID {
		t.Fatalf("issue = (%s, %s, %s) after a same-lab batch, want it unchanged (in_progress, %s, %s)", status, typ, id, beforeType, beforeID)
	}
	batch(openai)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_review" || id != openai {
		t.Fatalf("issue = (%s, %s) after a cross-lab batch, want in_review assigned to %s", status, id, openai)
	}
}

// CHE-8929: labs come from the model price table, else the runtime provider
// (service.LabOf), not from MULTICA_VOTE_GATE_LABS. An Anthropic author gets the
// OpenAI reviewer with the registry unset, a same-lab reviewer is still
// refused, and an agent that cannot be placed stays unknown and is refused.
func TestReviewerHandler_LabsNeedNoVoteGateRegistry(t *testing.T) {
	t.Setenv("MULTICA_VOTE_GATE_LABS", "")
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	terra := reviewerAgent(t, "codex", "gpt-6.1-terra")
	unplaceable := reviewerAgent(t, "hermes", "model-not-in-the-price-table")

	t.Run("cross-lab reviewer is picked", func(t *testing.T) {
		c := newReviewerCase(t, author, sameLab, terra)
		issueID := c.issue(t, author)
		updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
		if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_review" || id != terra {
			t.Fatalf("issue = (%s, %s), want in_review assigned to the OpenAI reviewer %s", status, id, terra)
		}
	})
	t.Run("same-lab reviewer is refused", func(t *testing.T) {
		c := newReviewerCase(t, author, sameLab)
		issueID := c.issue(t, author)
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "anthropic")
	})
	t.Run("unplaceable reviewer is refused as unknown", func(t *testing.T) {
		c := newReviewerCase(t, author, unplaceable)
		issueID := c.issue(t, author)
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "unknown")
	})
}

// roleTask is a completed task of agentID on the issue with one workflow_role
// row saying it ran at step with role, as the enqueue of a real run leaves it.
// An empty step is a wakeup run: it is queued for no workflow step.
func roleTask(t *testing.T, issueID, agentID, role, step string) string {
	t.Helper()
	var runtimeID, model string
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, agentID).Scan(&runtimeID, &model)
	cols := testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": model}
	if step != "" {
		cols["workflow_step"] = step
	}
	taskID := dbfx.Task(t, agentID, cols)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', $5::text, 'status', $6::text))`,
		testWorkspaceID, issueID, agentID, taskID, role, step)
	return taskID
}

// CHE-9002: only an agent that ran a work step is an author. The reviewer's own
// review run (its step is handed to an agent handler in the Default workflow)
// and a wakeup run are not authorship, so the reviewer of another lab stays
// eligible after it has run on the issue.
func TestReviewerHandler_ReviewAndWakeupRunsDoNotMakeTheReviewerAnAuthor(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	reviewer := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, reviewer)
	issueID := c.issue(t) // no unlabelled tasks: the evidence is the role rows below
	roleTask(t, issueID, author, "agent", "in_progress")
	roleTask(t, issueID, reviewer, "agent", "agent_review")
	roleTask(t, issueID, reviewer, "none", "")

	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)

	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_review" || typ != "agent" || id != reviewer {
		t.Fatalf("issue = (%s, %s, %s), want in_review assigned to the reviewer %s who only reviewed", status, typ, id, reviewer)
	}
}

func TestReviewerHandler_HistoricalReviewWakeupDoesNotCountAsAuthor(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"codex/*": "openai", "gemini/*": "google", "claude/*": "anthropic"},
	}}
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	google := reviewerAgent(t, "gemini", "gemini-3")
	claude := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := newReviewerCaseWith(t, setting, openai, google, claude)
	issueID := c.issue(t)
	roleTask(t, issueID, openai, "agent", "in_progress")

	historicalWakeupTask(t, issueID, openai, google, "agent_review", false)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_review" || typ != "agent" || id != google {
		t.Fatalf("issue = (%s, %s, %s), want in_review assigned to eligible Google reviewer %s", status, typ, id, google)
	}
}

func TestReviewerHandler_BlockedWakeupHandoffDoesNotBecomeAuthor(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"codex/*": "openai", "gemini/*": "google", "claude/*": "anthropic"},
	}}
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	google := reviewerAgent(t, "gemini", "gemini-3")
	claude := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := newReviewerCaseWith(t, setting, openai, google, claude)
	issueID := c.issue(t)
	roleTask(t, issueID, openai, "agent", "in_progress")
	historicalWakeupTask(t, issueID, openai, google, "blocked", true)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_review" || typ != "agent" || id != google {
		t.Fatalf("issue = (%s, %s, %s), want in_review assigned to eligible Google reviewer %s", status, typ, id, google)
	}
}

func TestReviewerHandler_WorkStepWakeupRemainsAuthor(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"codex/*": "openai", "gemini/*": "google"},
	}}
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	google := reviewerAgent(t, "gemini", "gemini-3")
	c := newReviewerCaseWith(t, setting, openai, openai, google)
	issueID := c.issue(t)
	roleTask(t, issueID, openai, "agent", "in_progress")
	historicalWakeupTask(t, issueID, openai, google, "in_progress", false)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "google")
}

func TestReviewerHandler_ChainedWakeupIntoWorkStepRemainsAuthor(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"codex/*": "openai", "gemini/*": "google"},
	}}
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	google := reviewerAgent(t, "gemini", "gemini-3")
	c := newReviewerCaseWith(t, setting, openai, openai, google)
	issueID := c.issue(t)
	roleTask(t, issueID, openai, "agent", "in_progress")
	wakeupTask := historicalWakeupTask(t, issueID, openai, google, "blocked", false)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details)
		VALUES ($1, $2, 'agent', 'chained_run_entered', jsonb_build_object('task_id', $3::text, 'step', 'in_progress'))`,
		testWorkspaceID, issueID, wakeupTask)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'agent', 'status', 'in_progress'))`,
		testWorkspaceID, issueID, google, wakeupTask)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress", "google")
}

func historicalWakeupTask(t *testing.T, issueID, authorID, wakeupAgentID, enqueueStep string, laterHandoffRole bool) string {
	t.Helper()
	dbfx.Exec(t, `UPDATE issue SET status = $2 WHERE id = $1`, issueID, enqueueStep)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details, created_at)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'status_changed', jsonb_build_object('from', 'in_progress', 'to', $4::text), now() - interval '1 second')`,
		testWorkspaceID, issueID, authorID, enqueueStep)
	var runtimeID, model string
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, wakeupAgentID).Scan(&runtimeID, &model)
	taskID := dbfx.Task(t, wakeupAgentID, testutil.Cols{
		"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": model,
		"context": `{"wakeup_id":"00000000-0000-0000-0000-000000000001"}`,
	})
	if laterHandoffRole {
		dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details, created_at)
			VALUES ($1, $2, 'agent', $3::text::uuid, 'routed', jsonb_build_object('from_status', $4::text, 'to_status', 'todo', 'owner_type', 'agent', 'owner_id', $5::text), now() + interval '1 second')`,
			testWorkspaceID, issueID, wakeupAgentID, enqueueStep, authorID)
		dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
			VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'role', 'agent', 'status', 'todo'))`,
			testWorkspaceID, issueID, wakeupAgentID, taskID)
	}
	dbfx.Exec(t, `UPDATE issue SET status = 'in_progress' WHERE id = $1`, issueID)
	return taskID
}

func TestReviewerHandler_LegacyReviewerHandoffDoesNotMakeReviewerAnAuthor(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"claude/*": "anthropic", "codex/*": "openai", "gemini/*": "google"},
	}}
	google := reviewerAgent(t, "gemini", "gemini-3")
	anthropic := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")

	t.Run("legacy handoff is eligible", func(t *testing.T) {
		c := newReviewerCaseWith(t, setting, google, anthropic, openai)
		issueID := c.issue(t)
		googleTask := roleTask(t, issueID, google, "agent", "in_progress")
		dbfx.Exec(t, `UPDATE agent_task_queue SET branch_name = $2 WHERE id = $1`, googleTask, "agent/google/che-11424-0123456789ab")
		var prID string
		dbfx.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, branch, pr_created_at, pr_updated_at)
			VALUES ($1, 1, 'multica-ai', 'multica', 991124, 'che-11424 google author', 'open', 'https://example.test/pr', 'agent/google/che-11424-0123456789ab', now(), now()) RETURNING id::text`, testWorkspaceID).Scan(&prID)
		dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1::uuid`, prID)
		dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1::uuid`, prID)
		dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2::uuid)`, issueID, prID)

		reviewerTask := roleTask(t, issueID, anthropic, "reviewer", "agent_review")
		dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
			VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'agent', 'status', 'in_progress'))`,
			testWorkspaceID, issueID, anthropic, reviewerTask)
		dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
			VALUES ($1, $2, 'agent', $3::text::uuid, 'status_changed', jsonb_build_object('from', 'agent_review', 'to', 'in_progress', 'handoff_to_id', $4::text))`,
			testWorkspaceID, issueID, anthropic, openai)
		roleTask(t, issueID, openai, "agent", "in_progress")

		updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
		if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_review" || typ != "agent" || id != anthropic {
			t.Fatalf("issue = (%s, %s, %s), want in_review assigned to eligible Anthropic reviewer %s", status, typ, id, anthropic)
		}
	})

	for _, tc := range []struct {
		name      string
		handoffTo func(anthropic, openai string) string
		chained   bool
	}{
		{name: "chained reviewer work remains authorship", handoffTo: func(_, openai string) string { return openai }, chained: true},
		{name: "same-owner handoff remains authorship", handoffTo: func(anthropic, _ string) string { return anthropic }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newReviewerCaseWith(t, setting, google, anthropic, openai)
			issueID := c.issue(t)
			roleTask(t, issueID, google, "agent", "in_progress")
			reviewerTask := roleTask(t, issueID, anthropic, "reviewer", "agent_review")
			dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
				VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'agent', 'status', 'in_progress'))`,
				testWorkspaceID, issueID, anthropic, reviewerTask)
			dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
				VALUES ($1, $2, 'agent', $3::text::uuid, 'status_changed', jsonb_build_object('from', 'agent_review', 'to', 'in_progress', 'handoff_to_id', $4::text))`,
				testWorkspaceID, issueID, anthropic, tc.handoffTo(anthropic, openai))
			roleTask(t, issueID, openai, "agent", "in_progress")
			if tc.chained {
				dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details)
					VALUES ($1, $2, 'agent', 'chained_run_entered', jsonb_build_object('task_id', $3::text, 'step', 'in_progress'))`, testWorkspaceID, issueID, reviewerTask)
			}
			wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
				"the reviewer is an author of this issue")
		})
	}
}

func TestReviewerHandler_OldHandoffCannotExcuseLaterReviewerWork(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"claude/*": "anthropic", "codex/*": "openai"},
	}}
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	reviewer := reviewerAgent(t, "codex", "gpt-5.5")
	other := reviewerAgent(t, "claude", "claude-opus-4-5")
	c := newReviewerCaseWith(t, setting, author, reviewer, other)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")

	// Round 1: the reviewer hands off to a different agent. Its status_changed
	// activity must not excuse a later task from the same reviewer.
	round1 := roleTask(t, issueID, reviewer, "reviewer", "agent_review")
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'agent', 'status', 'in_progress'))`,
		testWorkspaceID, issueID, reviewer, round1)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'status_changed', jsonb_build_object('from', 'agent_review', 'to', 'in_progress', 'handoff_to_id', $4::text))`,
		testWorkspaceID, issueID, reviewer, other)

	// Round 2: the same reviewer works and self-handoffs. The old round-1
	// handoff must not make this task look like a non-authoring handoff.
	round2 := roleTask(t, issueID, reviewer, "reviewer", "agent_review")
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'agent', 'status', 'in_progress'))`,
		testWorkspaceID, issueID, reviewer, round2)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'status_changed', jsonb_build_object('from', 'agent_review', 'to', 'in_progress', 'handoff_to_id', $3::text))`,
		testWorkspaceID, issueID, reviewer)
	roleTask(t, issueID, other, "agent", "in_progress")

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
		"the reviewer is an author of this issue")
}

func TestReviewerHandler_ExplicitOwnerRouteKeepsReviewerEligible(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"claude/*": "anthropic", "codex/*": "openai"},
	}}
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	reviewer := reviewerAgent(t, "codex", "gpt-5.5")
	other := reviewerAgent(t, "claude", "claude-opus-4-5")
	c := newReviewerCaseWith(t, setting, author, reviewer, other)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")

	round1 := roleTask(t, issueID, reviewer, "reviewer", "agent_review")
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'agent', 'status', 'todo'))`,
		testWorkspaceID, issueID, reviewer, round1)
	// Explicit --owner routes record the destination in `routed`, not in
	// status_changed.handoff_to_id. This activity belongs to the reviewer task
	// and must be treated as its cross-agent handoff evidence.
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'routed', jsonb_build_object('from_status', 'blocked', 'to_status', 'todo', 'owner_type', 'agent', 'owner_id', $4::text))`,
		testWorkspaceID, issueID, reviewer, other)

	roleTask(t, issueID, other, "agent", "in_progress")

	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_review" || typ != "agent" || id != reviewer {
		t.Fatalf("issue = (%s, %s, %s), want in_review assigned to eligible reviewer %s", status, typ, id, reviewer)
	}
}

func TestReviewerHandler_ExplicitOwnerRouteDoesNotExcuseChainedWork(t *testing.T) {
	setting := map[string]any{"review_independence": map[string]any{
		"attribute": "lab", "rule": reviewindependence.Rule,
		"agent_values": map[string]any{"claude/*": "anthropic", "codex/*": "openai"},
	}}
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	reviewer := reviewerAgent(t, "codex", "gpt-5.5")
	other := reviewerAgent(t, "claude", "claude-opus-4-5")
	c := newReviewerCaseWith(t, setting, author, reviewer, other)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")

	taskID := roleTask(t, issueID, reviewer, "reviewer", "agent_review")
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'agent', 'status', 'todo'))`,
		testWorkspaceID, issueID, reviewer, taskID)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'routed', jsonb_build_object('from_status', 'blocked', 'to_status', 'todo', 'owner_type', 'agent', 'owner_id', $4::text))`,
		testWorkspaceID, issueID, reviewer, other)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details)
		VALUES ($1, $2, 'agent', 'chained_run_entered', jsonb_build_object('task_id', $3::text, 'step', 'todo'))`,
		testWorkspaceID, issueID, taskID)
	roleTask(t, issueID, other, "agent", "in_progress")

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
		"the reviewer is an author of this issue")
}

// An agent that ran a work step is still an author, whatever else it ran.
func TestReviewerHandler_AgentThatRanAWorkStepIsStillRefused(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	coder := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, coder)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")
	roleTask(t, issueID, coder, "agent", "agent_review")
	roleTask(t, issueID, coder, "agent", "in_progress")

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
		"the reviewer is an author of this issue")
}

// CHE-9002 (planner ruling): the agent that authored a linked PR is an author
// whatever step it ran. Here the PR author has only a wakeup run, on the PR
// branch before the PR was opened, and is still refused as the reviewer.
func TestReviewerHandler_PRAuthorWithOnlyAWakeupRunIsStillRefused(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	prAuthor := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, prAuthor)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")
	wakeup := roleTask(t, issueID, prAuthor, "none", "")
	roleTask(t, issueID, prAuthor, "agent", "agent_review")

	const branch = "agent/prauthor/che-9002-0123456789ab"
	dbfx.Exec(t, `UPDATE agent_task_queue SET branch_name = $2 WHERE id = $1`, wakeup, branch)
	var prID string
	dbfx.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, branch, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'multica-ai', 'multica', 990002, 'che-9002 pr author', 'open', 'https://example.test/pr', $2, now() + interval '1 hour', now())
		RETURNING id::text`, testWorkspaceID, branch).Scan(&prID)
	dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1::uuid`, prID)
	dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1::uuid`, prID)
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2::uuid)`, issueID, prID)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
		"the reviewer is an author of this issue")
}

// linkPR links a PR with no branch to the issue and makes the handler read the
// given commits for it. A nil error with nil commits is an empty PR.
func linkCommitPR(t *testing.T, issueID string, number int, commits []reviewindependence.PRCommit, readErr error) {
	t.Helper()
	var prID string
	dbfx.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'multica-ai', 'multica-fixture', $2, 'che-9319 pr', 'open', 'https://example.test/pr', now(), now())
		RETURNING id::text`, testWorkspaceID, number).Scan(&prID)
	dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1::uuid`, prID)
	dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1::uuid`, prID)
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2::uuid)`, issueID, prID)
	testHandler.readPRCommits = func(context.Context, int64, string, string, int32) ([]reviewindependence.PRCommit, error) {
		return commits, readErr
	}
	t.Cleanup(func() { testHandler.readPRCommits = nil })
}

var (
	anthropicCommit = reviewindependence.PRCommit{SHA: "fe81d960b4a5c0ffee", AuthorEmail: "claude@vendor-a.example", CommitterEmail: "noreply@github.com"}
	openaiCommit    = reviewindependence.PRCommit{SHA: "0123456789abcdef", Message: "fix\n\nCo-authored-by: Codex <codex@vendor-b.example>"}
)

// workspace configuration of the replay: the values and identities are the
// workspace's, not the server's.
var reviewIndependenceTestSetting = map[string]any{"review_independence": map[string]any{
	"attribute": "lab", "rule": reviewindependence.Rule,
	"agent_values":      map[string]any{"claude/*": "anthropic", "codex/*": "openai"},
	"commit_identities": map[string]any{"vendor-a.example": "anthropic", "codex@vendor-b.example": "openai"},
}}

func commitReviewerCase(t *testing.T, author, terra string) reviewerCase {
	return newReviewerCaseWith(t, reviewIndependenceTestSetting, reviewerAgent(t, "claude", "claude-sonnet-5-5"), author, terra)
}

// CHE-9319 replay of CHE-7731: the only commit is Anthropic's; the OpenAI agent
// ran only status moves (a run at in_progress, no code). It is not an author, so
// it can review.
func TestReviewerHandler_StatusOnlyRunIsNotAnAuthorWhenCommitsAreKnown(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	terra := reviewerAgent(t, "codex", "gpt-5.5")
	c := commitReviewerCase(t, author, terra)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")
	roleTask(t, issueID, terra, "agent", "in_progress")
	linkCommitPR(t, issueID, 990101, []reviewindependence.PRCommit{anthropicCommit}, nil)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)

	if _, _, id := issueStatusAndAssignee(t, issueID); id != terra {
		t.Fatalf("assignee = %s, want the OpenAI agent %s that never committed", id, terra)
	}
}

// The same replay with the setting absent keeps today's rule: both run, both
// labs are authors, and the move is refused.
func TestReviewerHandler_SettingAbsentKeepsTheRunRule(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	terra := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, reviewerAgent(t, "claude", "claude-sonnet-5-5"), author, terra)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")
	roleTask(t, issueID, terra, "agent", "in_progress")
	linkCommitPR(t, issueID, 990100, []reviewindependence.PRCommit{anthropicCommit}, nil)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
		"anthropic", "openai", "run ")
}

// A commit of the second value still makes it an author value, and the refusal
// names the attribute and the commits behind each value.
func TestReviewerHandler_CommitOfAValueMakesItAnAuthorValue(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	terra := reviewerAgent(t, "codex", "gpt-5.5")
	c := commitReviewerCase(t, author, terra)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")
	roleTask(t, issueID, terra, "agent", "in_progress")
	linkCommitPR(t, issueID, 990102, []reviewindependence.PRCommit{anthropicCommit, openaiCommit}, nil)

	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
		"author lab values", "anthropic", "openai", "commit fe81d960b4a5", "commit 0123456789ab")
}

// Commit evidence that cannot be read, or that has a commit with no mapped
// identity (including a look-alike domain), keeps the run rule (fail closed).
func TestReviewerHandler_UnreadableOrUnmappedCommitsKeepTheRunRule(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	terra := reviewerAgent(t, "codex", "gpt-5.5")
	for name, tc := range map[string]struct {
		commits []reviewindependence.PRCommit
		err     error
	}{
		"read error":      {err: errors.New("github down")},
		"unmapped commit": {commits: []reviewindependence.PRCommit{anthropicCommit, {SHA: "aaaaaaaaaaaa", Message: "plain"}}},
		"look-alike":      {commits: []reviewindependence.PRCommit{{SHA: "bbbbbbbbbbbb", AuthorEmail: "x@sub.vendor-a.example"}}},
		"no commits read": {},
	} {
		t.Run(name, func(t *testing.T) {
			c := commitReviewerCase(t, author, terra)
			issueID := c.issue(t)
			roleTask(t, issueID, author, "agent", "in_progress")
			roleTask(t, issueID, terra, "agent", "in_progress")
			linkCommitPR(t, issueID, 990103, tc.commits, tc.err)
			wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}), issueID, "in_progress",
				"run ", "anthropic", "openai")
		})
	}
}
