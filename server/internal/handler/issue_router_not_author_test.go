package handler

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"net/http"
	"testing"
)

// CHE-12075: the configured Router (background_agents.routing.agent_id) never
// implements. Moving into an author step resolves the table author over a
// kept, sticky or assigned Router, and refuses when only the Router resolves.

func (c authorCase) setRouter(t *testing.T, routerID string) {
	t.Helper()
	dbfx.Exec(t, `UPDATE workspace SET settings = coalesce(settings, '{}'::jsonb) || jsonb_build_object('background_agents', jsonb_build_object('routing', jsonb_build_object('agent_id', $2::text, 'statuses', '["todo"]'::jsonb))) WHERE id = $1`, testWorkspaceID, routerID)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'background_agents' WHERE id = $1`, testWorkspaceID)
	})
}

func TestRouterNeverKeepsAuthorStep_AssignedRouterGivesWayToTableAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	c.setRouter(t, c.person)
	issueID := c.issue(t)
	dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, c.person)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	if _, typ, id := issueStatusAndAssignee(t, issueID); typ != "agent" || id != c.authorID {
		t.Fatalf("assignee = (%s, %s), want the table author %s, not the Router", typ, id, c.authorID)
	}
}

func TestRouterNeverKeepsAuthorStep_StickyRouterGivesWayOnReentry(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	issueID := c.issue(t)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	updateIssueForTest(t, issueID, map[string]any{"assignee_type": "agent", "assignee_id": c.person}).Want(http.StatusOK) // person becomes sticky author
	c.setRouter(t, c.person)
	updateIssueForTest(t, issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	if _, _, id := issueStatusAndAssignee(t, issueID); id != c.authorID {
		t.Fatalf("assignee = %s, want the table author %s over the sticky Router", id, c.authorID)
	}
}

func TestRouterNeverKeepsAuthorStep_RefusesWhenOnlyRouterResolves(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.person)
	c.setRouter(t, c.person)
	issueID := c.issue(t)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusConflict)

	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "todo" {
		t.Fatalf("status = %s, want todo: a refused move leaves the issue where it was", status)
	}
}

func TestRouterNeverKeepsAuthorStep_NamedAssigneeIsNotOverridden(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	c.setRouter(t, c.person)
	issueID := c.issue(t)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress", "assignee_type": "agent", "assignee_id": c.person}).Want(http.StatusOK)

	if _, _, id := issueStatusAndAssignee(t, issueID); id != c.person {
		t.Fatalf("assignee = %s, want the explicitly named agent %s", id, c.person)
	}
}

// A decision answer resumes a parked issue by a direct status write. The
// Router must not be handed an author step that way (CHE-12075).
func TestRouterHoldsAuthorStep_DecisionResume(t *testing.T) {
	c := newAuthorCase(t)
	c.setRouter(t, c.person)
	routerIssue := c.issue(t)
	dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, routerIssue, c.person)
	otherIssue := c.issue(t)
	dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, otherIssue, c.authorID)

	load := func(id string) db.Issue {
		issue, err := testHandler.Queries.GetIssueInWorkspace(context.Background(), db.GetIssueInWorkspaceParams{WorkspaceID: parseUUID(testWorkspaceID), ID: parseUUID(id)})
		if err != nil {
			t.Fatal(err)
		}
		return issue
	}
	ctx := context.Background()
	if !routerHoldsAuthorStep(ctx, testHandler.Queries, load(routerIssue), "in_progress") {
		t.Error("Router resuming into in_progress must be held")
	}
	if routerHoldsAuthorStep(ctx, testHandler.Queries, load(routerIssue), "todo") {
		t.Error("a routing status is the Router's own step")
	}
	if routerHoldsAuthorStep(ctx, testHandler.Queries, load(otherIssue), "in_progress") {
		t.Error("a non-Router assignee resumes normally")
	}
}

// answeredRouterIssue parks a fresh decision-card issue under the Router and
// delivers a real card answer through the delivery runner.
func (c authorCase) answeredRouterIssue(t *testing.T) (issueID string, issueAfter func() (status, assignee string)) {
	t.Helper()
	resetDecisionLease(t)
	fixture := newCardFixture(t)
	issueID = fixture.issueID
	dbfx.Exec(t, `UPDATE issue SET title = 'feat(x): router resume', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, c.person)
	dbfx.Exec(t, `UPDATE issue_decision_park SET prior_status = 'in_progress' WHERE issue_id = $1`, issueID)
	// Isolate the park resume: a decision wait would restore its saved
	// placement instead (the separate episode path).
	dbfx.Exec(t, `DELETE FROM decision_wait WHERE issue_id = $1`, issueID)
	if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option B"}); err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)
	_, runner := newDecisionRunnerFixture(t)
	// The asker is gone, so the live-executor shortcut cannot resolve the
	// author: only the capability table can.
	dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, fixture.agentID)
	decisionPass(t, runner)
	return issueID, func() (string, string) {
		status, _, id := issueStatusAndAssignee(t, issueID)
		return status, id
	}
}

// End to end: a delivered card answer resumes a Router-assigned parked issue
// onto the resolved author, never back onto the Router.
func TestRouterDecisionResume_AssignsResolvedAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	c.setRouter(t, c.person)
	_, after := c.answeredRouterIssue(t)

	if status, id := after(); status != "in_progress" || id != c.authorID {
		t.Fatalf("after the answer = (%s, %s), want in_progress for the author %s (router %s)", status, id, c.authorID, c.person)
	}
}

// When no author resolves, the delivered answer's resume is refused visibly:
// the issue never lands in_progress on the Router, does not stay parked in
// need_decision with every card answered (CHE-12570), and a system comment
// says why.
func TestRouterDecisionResume_RefusesVisiblyWithoutAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.setRouter(t, c.person)
	issueID, after := c.answeredRouterIssue(t)

	if status, id := after(); status != "blocked" {
		t.Fatalf("after the answer = (%s, %s), want blocked: not in_progress on the Router, not stranded in need_decision", status, id)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND type = 'system' AND content LIKE '%resume to%refused%'`, issueID); n != 1 {
		t.Fatalf("refusal comments = %d, want 1", n)
	}
	// One outcome: the issue is already in blocked when the answer lands, so the
	// comment says it stays there and says nothing about a move or about keeping
	// a status it does not hold (CHE-12670).
	var content string
	dbfx.QueryRow(t, `SELECT content FROM comment WHERE issue_id = $1 AND type = 'system' AND content LIKE '%resume to%refused%'`, issueID).Scan(&content)
	if !strings.Contains(content, "stays in `blocked`") || strings.Contains(content, "moves to") || strings.Contains(content, "keeps its status") {
		t.Fatalf("refusal comment must state only that the issue stays in blocked, got %q", content)
	}
}

// CHE-12570: an override scoped to one workflow (<workflow_id>:<status>) makes
// its agent a Router in that workflow only. Another workflow's author step
// still resolves the capability-routing author.
func TestRouterOverrideScopedToOtherWorkflowDoesNotDisqualifyAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	c.setRouter(t, c.person)
	otherWorkflow := "11111111-2222-4333-8444-555555555555"
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{background_agents,routing,overrides}', jsonb_build_object($2::text, $3::text)) WHERE id = $1`, testWorkspaceID, otherWorkflow+":need_decision", c.authorID)
	issueID := c.issue(t)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || id != c.authorID {
		t.Fatalf("after the move = (%s, %s), want in_progress for the author %s: the other workflow's override must not make it a Router here", status, id, c.authorID)
	}
}

func TestRouterAgentIDsScopesWorkflowOverrides(t *testing.T) {
	primary, fallback, statusWide, scoped, foreign := "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000005"
	cfg := RoutingAgentConfig{AgentID: primary, FallbackAgentID: fallback, Overrides: map[string]string{
		"blocked":            statusWide,
		"wf-a:need_decision": scoped,
		"wf-b:need_decision": foreign,
	}}
	is := func(ids map[pgtype.UUID]bool, raw string) bool { return ids[parseUUID(raw)] }

	inA := routerAgentIDs(cfg, "wf-a")
	for _, want := range []string{primary, fallback, statusWide, scoped} {
		if !is(inA, want) {
			t.Errorf("%s must be a Router in wf-a", want)
		}
	}
	if is(inA, foreign) {
		t.Error("wf-b's override must not make its agent a Router in wf-a")
	}
	none := routerAgentIDs(cfg, "")
	if !is(none, statusWide) || is(none, scoped) || is(none, foreign) {
		t.Error("with no workflow only the status-wide overrides apply")
	}
}

// CHE-12670: the refusal names the disqualified agent and the setting behind it.
func TestRouterNeverKeepsAuthorStep_RefusalNamesAgentAndSetting(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.person)
	c.setRouter(t, c.person)
	issueID := c.issue(t)

	body := updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusConflict).Text()

	for _, want := range []string{c.person, "background_agents.routing.agent_id"} {
		if !strings.Contains(body, want) {
			t.Fatalf("refusal %q does not name %q", body, want)
		}
	}
}

// CHE-12670: a stale override on an unused workflow, and one on a step that is
// not a routing step, name the author of a chore. The author must not become a
// Router, so todo -> in_progress assigns it.
func TestRouterStaleOverrideOfAuthor_DoesNotRefuseChoreAuthorStep(t *testing.T) {
	for name, key := range map[string]string{
		"unused workflow, routing step": "bf3f7c66-956c-406b-9f21-9ffb64d61215:need_decision",
		"unused workflow, other step":   "bf3f7c66-956c-406b-9f21-9ffb64d61215:in_review",
		"bare non-routing step":         "in_review",
	} {
		t.Run(name, func(t *testing.T) {
			c := newAuthorCase(t)
			c.routeType(t, "chore", c.authorID)
			c.setRouter(t, c.person)
			dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{background_agents,routing,overrides}', jsonb_build_object($2::text, $3::text)) WHERE id = $1`, testWorkspaceID, key, c.authorID)
			issueID := c.issueTitled(t, "chore(x): stale override")

			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

			if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || typ != "agent" || id != c.authorID {
				t.Fatalf("issue = (%s, %s, %s), want in_progress assigned to the author %s", status, typ, id, c.authorID)
			}
		})
	}
}
