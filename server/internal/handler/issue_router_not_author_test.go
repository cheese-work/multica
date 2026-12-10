package handler

import (
	"context"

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

// parkedRouterIssue parks an in_progress issue assigned to the Router and
// returns it parked, ready for the answer's unpark.
func (c authorCase) parkedRouterIssue(t *testing.T) (string, db.Issue) {
	t.Helper()
	issueID := c.issue(t)
	dbfx.Exec(t, `UPDATE issue SET status = 'in_progress', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, c.person)
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	parked, _, err := parkIssueForDecision(context.Background(), testHandler.Queries, issue)
	if err != nil || parked.Status == "in_progress" {
		t.Fatalf("park: status %q, err %v", parked.Status, err)
	}
	dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, c.person)
	parked, err = testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	return issueID, parked
}

// End to end: the answer resumes a Router-assigned parked issue onto the
// resolved author, never back onto the Router.
func TestRouterDecisionResume_AssignsResolvedAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	c.setRouter(t, c.person)
	issueID, parked := c.parkedRouterIssue(t)

	back, _, err := unparkIssueAfterDecision(context.Background(), testHandler.Queries, parked, nil)
	if err != nil {
		t.Fatal(err)
	}
	if back.Status != "in_progress" || uuidToString(back.AssigneeID) != c.authorID {
		t.Fatalf("resume = (%s, %s), want in_progress for the author %s", back.Status, uuidToString(back.AssigneeID), c.authorID)
	}
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || id != c.authorID {
		t.Fatalf("stored = (%s, %s), want in_progress for %s", status, id, c.authorID)
	}
}

// When no author resolves, the resume is refused visibly: the issue keeps its
// status and a system comment says why.
func TestRouterDecisionResume_RefusesVisiblyWithoutAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.setRouter(t, c.person)
	issueID, parked := c.parkedRouterIssue(t)

	back, _, err := unparkIssueAfterDecision(context.Background(), testHandler.Queries, parked, nil)
	if err != nil {
		t.Fatal(err)
	}
	if back.Status == "in_progress" {
		t.Fatalf("status = in_progress: the Router would implement")
	}
	var n int
	dbfx.QueryRow(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND type = 'system' AND content LIKE '%resume to%refused%'`, issueID).Scan(&n)
	if n != 1 {
		t.Fatalf("refusal comments = %d, want 1", n)
	}
}
