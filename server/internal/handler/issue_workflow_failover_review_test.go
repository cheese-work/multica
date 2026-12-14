package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const failoverExhaustedReason = "review-gate: provider diversity not satisfiable: reviewer pool exhausted by breaker"

func newFailoverReviewCase(t *testing.T, withBlocked bool, mutate func(c *thirdLabCase, settings map[string]any)) thirdLabCase {
	t.Helper()
	testHandler.workflowFailoverFinalDecision = true
	t.Cleanup(func() { testHandler.workflowFailoverFinalDecision = false })
	c := newThirdLabCase(t, false, withBlocked, func(c thirdLabCase) string { return c.openaiRev })
	// A model the offline catalog resolves to a breaker provider.
	dbfx.Exec(t, `UPDATE agent SET model = 'gemini-3.1-pro' WHERE id = ANY($1::uuid[])`, []string{c.googleRev, c.googleAuthor})
	settings := map[string]any{
		"capability_routing": map[string]any{
			"default": map[string]any{"author": c.anthropicAuthor, "reviewers": []string{c.openaiRev, c.googleRev}},
		},
		"workflow_failover": map[string]any{
			"enabled": true,
			"routes": map[string]any{
				c.openaiRev: []map[string]string{{"agent_id": c.googleRev, "runtime_id": agentRuntime(t, c.googleRev)}},
			},
		},
	}
	if mutate != nil {
		mutate(&c, settings)
	}
	setWorkspaceSettings(t, mustJSON(t, settings))
	return c
}

func agentRuntime(t *testing.T, agentID string) string {
	t.Helper()
	var rt string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&rt)
	return rt
}

func failoverActiveTasks(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched','running')`, issueID)
}

func failoverTypedActivities(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'review_provider_diversity_blocked' AND details->>'reason_code' = $2 AND details->>'message' LIKE '%' || $3 || '%'`,
		issueID, reasonCodeReviewerPoolExhaustedByBreaker, failoverExhaustedReason)
}

func TestWorkflowFailoverReviewerPoolExhaustedByBreaker(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): breaker exhausted", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status = %q, want blocked", status)
	}
	if n := failoverTypedActivities(t, issueID); n != 1 {
		t.Fatalf("typed activity = %d, want 1", n)
	}
	if n := failoverActiveTasks(t, issueID); n != 0 {
		t.Fatalf("active tasks = %d, want 0 (blocked handler must not run)", n)
	}
	// An unchanged repeat from blocked acknowledges the parked result (r2 F1):
	// 200, still blocked with the same cause, no second activity or task.
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status after repeat = %q, want blocked", status)
	}
	if n := failoverTypedActivities(t, issueID); n != 1 || failoverActiveTasks(t, issueID) != 0 {
		t.Fatalf("repeat duplicated evidence: activity=%d tasks=%d", n, failoverActiveTasks(t, issueID))
	}
	// Reset alone leaves it blocked; a deliberate retry after closure routes one reviewer.
	dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider IN ('openai','google')`, testWorkspaceID)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status after reset = %q, want blocked", status)
	}
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	status, typ, id := issueStatusAndAssignee(t, issueID)
	if status != statusAgentReview || typ != "agent" || id != c.openaiRev {
		t.Fatalf("retry = (%s,%s,%s), want agent_review openai reviewer", status, typ, id)
	}
}

func TestWorkflowFailoverReviewerReroutesToHealthyRouteMember(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	issueID := c.issue(t, "fix(router): reroute", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || id != c.googleRev {
		t.Fatalf("got (%s,%s), want agent_review google reviewer", status, id)
	}
}

func TestWorkflowFailoverReviewerUnlistedHealthyReviewerNotEligible(t *testing.T) {
	c := newFailoverReviewCase(t, true, func(c *thirdLabCase, settings map[string]any) {
		settings["workflow_failover"].(map[string]any)["routes"] = map[string]any{
			c.openaiRev: []map[string]string{{"agent_id": c.openaiAuthor, "runtime_id": agentRuntime(t, c.openaiAuthor)}},
		}
		settings["capability_routing"].(map[string]any)["default"].(map[string]any)["reviewers"] = []string{c.openaiRev, c.openaiAuthor, c.googleRev}
	})
	seedProviderBreaker(t, "openai", "open")
	issueID := c.issue(t, "fix(router): unlisted", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status = %q, want blocked (healthy google reviewer is outside the route)", status)
	}
	if failoverTypedActivities(t, issueID) != 1 {
		t.Fatal("typed activity missing")
	}
}

func TestWorkflowFailoverReviewerDisabledKeepsBaseline(t *testing.T) {
	c := newFailoverReviewCase(t, true, func(c *thirdLabCase, settings map[string]any) {
		settings["workflow_failover"].(map[string]any)["enabled"] = false
	})
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): disabled", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || id != c.openaiRev {
		t.Fatalf("got (%s,%s), want baseline openai reviewer", status, id)
	}
}

func TestWorkflowFailoverReviewerHandlerlessBlockedStepParks(t *testing.T) {
	c := newFailoverReviewCase(t, false, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): handlerless blocked", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status = %q, want blocked", status)
	}
	if failoverTypedActivities(t, issueID) != 1 {
		t.Fatal("typed activity missing for handlerless blocked terminal")
	}
	if n := failoverActiveTasks(t, issueID); n != 0 {
		t.Fatalf("tasks = %d, want 0", n)
	}
}

func TestWorkflowFailoverReviewerMissingBlockedStepRefusesAndPreserves(t *testing.T) {
	c := newFailoverReviewCase(t, false, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	// A workflow with no blocked step at all (not a handlerless one).
	dbfx.Exec(t, `UPDATE issue_workflow SET steps = (SELECT coalesce(jsonb_agg(s), '[]'::jsonb) FROM jsonb_array_elements(steps) s WHERE s->>'status_key' <> 'blocked') WHERE id = $1`, projectWorkflowID(t, c.projectID))
	issueID := c.issue(t, "fix(router): missing blocked step", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusConflict)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "in_progress" {
		t.Fatalf("status = %q, want in_progress preserved", status)
	}
	if failoverActiveTasks(t, issueID) != 0 || failoverTypedActivities(t, issueID) != 0 {
		t.Fatal("want no task and no blocked-outcome activity")
	}
}

func seedStickyReviewer(t *testing.T, issueID, agentID string) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO issue_step_assignee (issue_id, status_key, workspace_id, assignee_type, assignee_id, set_by_type, set_by_id)
		VALUES ($1, $2, $3, 'agent', $4, 'member', $5)`, issueID, statusAgentReview, testWorkspaceID, agentID, testUserID)
}

func TestWorkflowFailoverReviewerStickyReroutesToHealthyRouteMember(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	issueID := c.issue(t, "fix(router): sticky reroute", c.anthropicAuthor)
	seedStickyReviewer(t, issueID, c.openaiRev)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || id != c.googleRev {
		t.Fatalf("got (%s,%s), want agent_review google reviewer", status, id)
	}
}

func TestWorkflowFailoverReviewerStickyExhaustedParksBlocked(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): sticky exhausted", c.anthropicAuthor)
	seedStickyReviewer(t, issueID, c.openaiRev)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status = %q, want blocked", status)
	}
	if failoverTypedActivities(t, issueID) != 1 || failoverActiveTasks(t, issueID) != 0 {
		t.Fatal("want one typed activity and no active task")
	}
}

func TestWorkflowFailoverReviewerExplicitOverrideIsNotRerouted(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	issueID := c.issue(t, "fix(router): explicit override", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{
		"status": statusAgentReview, "assignee_type": "agent", "assignee_id": c.openaiRev,
	}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || id != c.openaiRev {
		t.Fatalf("got (%s,%s), want explicit openai reviewer kept", status, id)
	}
}

func newFailoverAuthorCase(t *testing.T) thirdLabCase {
	t.Helper()
	c := newFailoverReviewCase(t, true, func(c *thirdLabCase, settings map[string]any) {
		settings["capability_routing"].(map[string]any)["default"].(map[string]any)["author"] = c.anthropicAuthor
		settings["workflow_failover"].(map[string]any)["routes"] = map[string]any{
			c.anthropicAuthor: []map[string]string{{"agent_id": c.googleAuthor, "runtime_id": agentRuntime(t, c.googleAuthor)}},
		}
	})
	setColumnHandoff(t, c.projectID, "in_progress", map[string]any{
		"handler": map[string]any{"type": "author"}, "instructions": "Implement.",
	}).Want(http.StatusOK)
	return c
}

func todoIssue(t *testing.T, c thirdLabCase, title string) string {
	t.Helper()
	return dbfx.Issue(t, title+" "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "todo"})
}

func TestWorkflowFailoverAuthorReroutesToHealthyRouteMember(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): author reroute")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || id != c.googleAuthor {
		t.Fatalf("got (%s,%s), want in_progress google author %s", status, id, c.googleAuthor)
	}
}

func TestWorkflowFailoverAuthorStickyUpdatedAndRoleHistoryInsertOnly(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): author sticky")
	seedStickyAuthor(t, issueID, c.anthropicAuthor)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'workflow_role', jsonb_build_object('role', 'author', 'status', 'in_progress', 'agent_id', $3::text))`,
		testWorkspaceID, issueID, c.anthropicAuthor)
	before := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issueID); id != c.googleAuthor {
		t.Fatalf("assignee = %s, want google author %s", id, c.googleAuthor)
	}
	var sticky string
	dbfx.QueryRow(t, `SELECT assignee_id::text FROM issue_step_assignee WHERE issue_id = $1 AND status_key = '$author'`, issueID).Scan(&sticky)
	if sticky != c.googleAuthor {
		t.Fatalf("sticky author = %s, want rerouted %s", sticky, c.googleAuthor)
	}
	if after := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID); after < before {
		t.Fatalf("workflow_role history shrank: %d -> %d", before, after)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'agent_id' = $2`, issueID, c.anthropicAuthor); n != 1 {
		t.Fatalf("original author role rows = %d, want the seeded 1 untouched", n)
	}
}

func TestWorkflowFailoverAuthorDecisionDriftBetweenDecideAndWriteRefused(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): author drift")
	prev, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	params := db.UpdateIssueParams{
		ID: prev.ID, ProjectID: prev.ProjectID,
		Title:         pgtype.Text{String: prev.Title, Valid: true},
		Description:   prev.Description,
		Status:        pgtype.Text{String: "in_progress", Valid: true},
		Priority:      pgtype.Text{String: prev.Priority, Valid: true},
		AssigneeType:  prev.AssigneeType,
		AssigneeID:    prev.AssigneeID,
		DueDate:       prev.DueDate,
		StartDate:     prev.StartDate,
		ParentIssueID: prev.ParentIssueID,
		Position:      pgtype.Float8{Float64: prev.Position, Valid: true},
	}
	_, wfWrite, err := testHandler.decideIssueWorkflow(context.Background(), prev, &params, true, false, false, workflowCaller{})
	if err != nil {
		t.Fatal(err)
	}
	if got := uuidToString(params.AssigneeID); got != c.googleAuthor {
		t.Fatalf("pre-lock decision assignee = %s, want rerouted google author %s", got, c.googleAuthor)
	}
	// The breaker closes between the decision and the locked write.
	dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = 'anthropic'`, testWorkspaceID)
	tx, err := testPool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	err = wfWrite.lockIssueAndVerify(context.Background(), testHandler, testHandler.Queries.WithTx(tx))
	if !errors.Is(err, errWorkflowChanged) {
		t.Fatalf("verify after breaker drift = %v, want errWorkflowChanged", err)
	}
}

func TestWorkflowFailoverAuthorActorCannotInvokeRoutedAgentKeepsOriginal(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	var ownerID string
	dbfx.Cleanup(t, `DELETE FROM "user" WHERE email = 'failover-route-owner@multica.test'`)
	dbfx.Exec(t, `DELETE FROM "user" WHERE email = 'failover-route-owner@multica.test'`)
	dbfx.QueryRow(t, `INSERT INTO "user" (name, email) VALUES ('Failover Route Owner', 'failover-route-owner@multica.test') RETURNING id::text`).Scan(&ownerID)
	dbfx.Exec(t, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`, testWorkspaceID, ownerID)
	dbfx.Exec(t, `UPDATE agent SET permission_mode = 'private', owner_id = $2 WHERE id = $1`, c.googleAuthor, ownerID)
	dbfx.Exec(t, `UPDATE agent SET owner_id = $2 WHERE id = $1`, c.googleAuthor, testUserID)
	ctl := todoIssue(t, c, "fix(router): author actor access control")
	updateIssueForTest(t, ctl, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, ctl); id != c.googleAuthor {
		t.Fatalf("control: owner actor got assignee %s, want routed google author %s", id, c.googleAuthor)
	}
	// The agent stays otherwise eligible: its runtime is public, so the
	// selector's owner/runtime filters admit it. Only the caller (a non-owner
	// member) may not invoke this private agent.
	dbfx.Exec(t, `UPDATE agent_runtime SET visibility = 'public' WHERE id = $1`, agentRuntime(t, c.googleAuthor))
	dbfx.Exec(t, `UPDATE agent SET owner_id = $2 WHERE id = $1`, c.googleAuthor, ownerID)
	issueID := todoIssue(t, c, "fix(router): author actor access")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issueID); id == c.googleAuthor {
		t.Fatalf("assignee = routed google author %s, but the actor may not invoke it", id)
	}
}

func seedStickyAuthor(t *testing.T, issueID, agentID string) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO issue_step_assignee (issue_id, status_key, workspace_id, assignee_type, assignee_id, set_by_type, set_by_id)
		VALUES ($1, '$author', $2, 'agent', $3, 'member', $4)`, issueID, testWorkspaceID, agentID, testUserID)
}

func TestWorkflowFailoverReviewerAuthorUnionExcludesBothLabs(t *testing.T) {
	c := newFailoverReviewCase(t, true, func(c *thirdLabCase, settings map[string]any) {
		settings["workflow_failover"].(map[string]any)["routes"] = map[string]any{
			c.openaiRev: []map[string]string{{"agent_id": c.anthropicRev, "runtime_id": agentRuntime(t, c.anthropicRev)}},
		}
		settings["capability_routing"].(map[string]any)["default"].(map[string]any)["reviewers"] = []string{c.openaiRev, c.anthropicRev}
	})
	seedProviderBreaker(t, "openai", "open")
	// Authors from Anthropic (A) and OpenAI (B): neither lab may review.
	issueID := c.issue(t, "fix(router): author union", c.anthropicAuthor, c.openaiAuthor)
	// Authors of both labs leave no reviewer; the refusal is the legacy
	// all-author conflict (not the breaker code) and the state is preserved.
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusConflict)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "in_progress" {
		t.Fatalf("status = %q, want in_progress preserved", status)
	}
	if failoverActiveTasks(t, issueID) != 0 || failoverTypedActivities(t, issueID) != 0 {
		t.Fatal("want no task and no breaker-typed activity")
	}
}

// agentCallerMove moves the issue as the running anthropic author, the way an
// agent's own task token reaches the handler.
func agentCallerMove(t *testing.T, c thirdLabCase, issueID string) *testutil.Response {
	t.Helper()
	taskID := dbfx.Task(t, c.anthropicAuthor, testutil.Cols{
		"issue_id": issueID, "runtime_id": agentRuntime(t, c.anthropicAuthor), "status": "running", "workflow_step": "in_progress",
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})
	return agentUpdateIssue(t, issueID, c.anthropicAuthor, taskID, map[string]any{"status": statusAgentReview})
}

func TestWorkflowFailoverAgentCallerAutomaticMoveReroutesReviewer(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	issueID := c.issue(t, "fix(router): agent caller reroute", c.anthropicAuthor)
	agentCallerMove(t, c, issueID).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || id != c.googleRev {
		t.Fatalf("got (%s,%s), want agent_review google reviewer", status, id)
	}
}

func TestWorkflowFailoverAgentCallerAutomaticMoveExhaustedParksBlocked(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): agent caller exhausted", c.anthropicAuthor)
	agentCallerMove(t, c, issueID).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status = %q, want blocked", status)
	}
	if failoverTypedActivities(t, issueID) != 1 {
		t.Fatal("typed activity missing for agent caller")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched')`, issueID); n != 0 {
		t.Fatalf("queued tasks = %d, want 0", n)
	}
}

func batchMoveInProgress(t *testing.T, issueID string) {
	t.Helper()
	w := httptest.NewRecorder()
	testHandler.BatchUpdateIssues(w, newRequestAs(testUserID, "POST", "/api/issues/batch-update?workspace_id="+testWorkspaceID,
		map[string]any{"issue_ids": []string{issueID}, "updates": map[string]any{"status": "in_progress"}}))
	if w.Code != http.StatusOK {
		t.Fatalf("batch-update: %d %s", w.Code, w.Body.String())
	}
}

// The batch path must pass the caller to the failover selector like the
// single-issue path: a non-owner member must not reroute to a private agent.
func TestWorkflowFailoverAuthorBatchActorCannotInvokeRoutedAgentKeepsOriginal(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	dbfx.Exec(t, `UPDATE agent SET owner_id = $2 WHERE id = $1`, c.googleAuthor, testUserID)
	ctl := todoIssue(t, c, "fix(router): batch actor control")
	batchMoveInProgress(t, ctl)
	if _, _, id := issueStatusAndAssignee(t, ctl); id != c.googleAuthor {
		t.Fatalf("control: owner actor got assignee %s, want routed google author %s", id, c.googleAuthor)
	}
	var ownerID string
	dbfx.Cleanup(t, `DELETE FROM "user" WHERE email = 'failover-batch-owner@multica.test'`)
	dbfx.Exec(t, `DELETE FROM "user" WHERE email = 'failover-batch-owner@multica.test'`)
	dbfx.QueryRow(t, `INSERT INTO "user" (name, email) VALUES ('Failover Batch Owner', 'failover-batch-owner@multica.test') RETURNING id::text`).Scan(&ownerID)
	dbfx.Exec(t, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`, testWorkspaceID, ownerID)
	dbfx.Exec(t, `UPDATE agent SET permission_mode = 'private', owner_id = $2 WHERE id = $1`, c.googleAuthor, ownerID)
	dbfx.Exec(t, `UPDATE agent_runtime SET visibility = 'public' WHERE id = $1`, agentRuntime(t, c.googleAuthor))
	issueID := todoIssue(t, c, "fix(router): batch actor access")
	batchMoveInProgress(t, issueID)
	if st, _, id := issueStatusAndAssignee(t, issueID); st != "in_progress" || id != c.anthropicAuthor {
		t.Fatalf("got (%s,%s), want in_progress with original author %s kept (batch actor may not invoke the routed agent)", st, id, c.anthropicAuthor)
	}
}

// A no-start move still resolves the final author through the selector; it
// only withholds the run.
func TestWorkflowFailoverAuthorNoStartReroutesWithoutTask(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): no-start reroute")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress", "suppress_run": true}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || id != c.googleAuthor {
		t.Fatalf("got (%s,%s), want in_progress google author %s", status, id, c.googleAuthor)
	}
	if n := failoverActiveTasks(t, issueID); n != 0 {
		t.Fatalf("active tasks = %d, want 0 under suppress_run", n)
	}
}

// A reviewer PASS leaves the review step; failover only applies on entering
// an author or reviewer step, so a PASS move is never rerouted even while
// both route members' breakers are open.
func TestWorkflowFailoverPassBoundaryMoveIsNotRerouted(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "anthropic", "open")
	issueID := c.issue(t, "fix(router): pass boundary", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{
		"status": statusAgentReview, "assignee_type": "agent", "assignee_id": c.openaiRev,
	}).Want(http.StatusOK)
	updateIssueForTest(t, issueID, map[string]any{"status": "done"}).Want(http.StatusOK)
	status, _, id := issueStatusAndAssignee(t, issueID)
	if status != "done" || id != c.openaiRev {
		t.Fatalf("got (%s,%s), want done with the reviewer %s kept", status, id, c.openaiRev)
	}
	if id == c.googleRev || id == c.googleAuthor {
		t.Fatalf("PASS move rerouted to failover member %s", id)
	}
	if failoverTypedActivities(t, issueID) != 0 {
		t.Fatal("want no breaker-typed activity on a PASS move")
	}
}

// A person confirmed a handoff preview bound to the baseline author before the
// breaker opened. The failover reroute would start a run the person never saw,
// so the write is refused as stale and nothing changes (V9 stale preview).
func TestWorkflowFailoverAuthorStalePreviewBoundToBaselineRefused(t *testing.T) {
	c := newFailoverAuthorCase(t)
	issueID := todoIssue(t, c, "fix(router): stale preview")
	seedProviderBreaker(t, "anthropic", "open")
	prevType, prevID := "", ""
	binding := map[string]any{
		"previous_assignee_type": prevType, "previous_assignee_id": prevID,
		"handler_type": "agent", "handler_id": c.anthropicAuthor,
	}
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress", "handoff_preview": binding}).Want(http.StatusConflict)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "todo" || id == c.googleAuthor {
		t.Fatalf("got (%s,%s), want todo untouched with no reroute", status, id)
	}
	if failoverActiveTasks(t, issueID) != 0 {
		t.Fatal("want no task after a refused stale write")
	}
}

// The reviewer decision is also re-verified under the lock: a breaker that
// closes between decide and write turns "exhausted, park" into "route".
func TestWorkflowFailoverReviewerDriftBetweenDecideAndWriteRefused(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): reviewer drift", c.anthropicAuthor)
	prev, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	params := db.UpdateIssueParams{
		ID: prev.ID, ProjectID: prev.ProjectID,
		Title:         pgtype.Text{String: prev.Title, Valid: true},
		Description:   prev.Description,
		Status:        pgtype.Text{String: statusAgentReview, Valid: true},
		Priority:      pgtype.Text{String: prev.Priority, Valid: true},
		AssigneeType:  prev.AssigneeType,
		AssigneeID:    prev.AssigneeID,
		DueDate:       prev.DueDate,
		StartDate:     prev.StartDate,
		ParentIssueID: prev.ParentIssueID,
		Position:      pgtype.Float8{Float64: prev.Position, Valid: true},
	}
	_, wfWrite, err := testHandler.decideIssueWorkflow(context.Background(), prev, &params, true, false, false, workflowCaller{})
	if err != nil {
		t.Fatal(err)
	}
	if params.Status.String != "blocked" {
		t.Fatalf("pre-lock decision status = %q, want blocked", params.Status.String)
	}
	dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = 'openai'`, testWorkspaceID)
	tx, err := testPool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := wfWrite.lockIssueAndVerify(context.Background(), testHandler, testHandler.Queries.WithTx(tx)); !errors.Is(err, errWorkflowChanged) {
		t.Fatalf("verify after reviewer breaker drift = %v, want errWorkflowChanged", err)
	}
}

func TestWorkflowFailoverStaticAgentHandlerReroutesToHealthyRouteMember(t *testing.T) {
	c := newFailoverAuthorCase(t)
	setColumnHandoff(t, c.projectID, "in_progress", handToAgent(c.anthropicAuthor, "Implement.")).Want(http.StatusOK)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): static reroute")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || id != c.googleAuthor {
		t.Fatalf("got (%s,%s), want in_progress google author %s", status, id, c.googleAuthor)
	}
}

func TestWorkflowFailoverReviewerChangedExhaustionRecordsRevisedHistory(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): changed exhaustion", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if n := failoverTypedActivities(t, issueID); n != 1 {
		t.Fatalf("typed activity = %d, want 1", n)
	}
	// Unchanged retry: still one row.
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if n := failoverTypedActivities(t, issueID); n != 1 {
		t.Fatalf("unchanged retry typed activity = %d, want 1", n)
	}
	// Changed route evidence while still exhausted: one more distinct row, no task.
	setWorkspaceSettings(t, mustJSON(t, map[string]any{
		"capability_routing": map[string]any{
			"default": map[string]any{"author": c.anthropicAuthor, "reviewers": []string{c.openaiRev, c.googleRev}},
		},
		"workflow_failover": map[string]any{
			"enabled": true,
			"routes": map[string]any{
				c.openaiRev:    []map[string]string{{"agent_id": c.googleRev, "runtime_id": agentRuntime(t, c.googleRev)}},
				c.anthropicRev: []map[string]string{{"agent_id": c.googleRev, "runtime_id": agentRuntime(t, c.googleRev)}},
			},
		},
	}))
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("status = %q, want blocked", status)
	}
	if n := failoverTypedActivities(t, issueID); n != 2 {
		t.Fatalf("changed exhaustion typed activity = %d, want 2", n)
	}
	if n := failoverActiveTasks(t, issueID); n != 0 {
		t.Fatalf("active tasks = %d, want 0", n)
	}
}

func TestWorkflowFailoverRoutingHandlerReroutesToHealthyRouteMember(t *testing.T) {
	c := newFailoverAuthorCase(t)
	// The routing agent is the automatic handler of todo; its provider is held
	// and its single route points at a healthy agent.
	setWorkspaceSettings(t, mustJSON(t, map[string]any{
		"capability_routing": map[string]any{
			"default": map[string]any{"author": c.anthropicAuthor, "reviewers": []string{c.openaiRev, c.googleRev}},
		},
		"background_agents": map[string]any{"routing": map[string]any{"agent_id": c.anthropicAuthor}},
		"workflow_failover": map[string]any{
			"enabled": true,
			"routes": map[string]any{
				c.anthropicAuthor: []map[string]string{{"agent_id": c.googleAuthor, "runtime_id": agentRuntime(t, c.googleAuthor)}},
			},
		},
	}))
	// A routing agent replaces a static agent handler; the held routing agent
	// then takes the same final decision.
	setColumnHandoff(t, c.projectID, "todo", handToAgent(c.openaiAuthor, "Triage.")).Want(http.StatusOK)
	// Routing needs the routing agent visible and its runtime live (CHE-4117).
	dbfx.Exec(t, `UPDATE agent SET visibility = 'workspace' WHERE id = $1`, c.anthropicAuthor)
	dbfx.Exec(t, `UPDATE agent_runtime SET status = 'online', last_seen_at = now() WHERE id = (SELECT runtime_id FROM agent WHERE id = $1)`, c.anthropicAuthor)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := dbfx.Issue(t, "fix(router): routing reroute "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "backlog"})
	updateIssueForTest(t, issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "todo" || id != c.googleAuthor {
		t.Fatalf("got (%s,%s), want todo routed to google author %s (anthropic=%s openai=%s)", status, id, c.googleAuthor, c.anthropicAuthor, c.openaiAuthor)
	}
	// Explicit override keeps the named agent, held or not.
	issue2 := dbfx.Issue(t, "fix(router): routing override "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "backlog"})
	updateIssueForTest(t, issue2, map[string]any{"status": "todo", "assignee_type": "agent", "assignee_id": c.anthropicAuthor}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issue2); id != c.anthropicAuthor {
		t.Fatalf("explicit override rerouted to %s, want %s", id, c.anthropicAuthor)
	}
}
