package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// CHE-12747: a needs:<cap> / host:<name> label restricts the routed author to
// the capability_authors agent; without one, routing is unchanged; an unmapped
// capability refuses the move instead of routing to an incapable host.

func (c authorCase) routeWithCapabilities(t *testing.T, author string, caps map[string]string) {
	t.Helper()
	table, _ := json.Marshal(map[string]any{"feat": map[string]any{
		"author": author, "reviewers": []string{c.reviewer}, "capability_authors": caps,
	}})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'capability_routing' WHERE id = $1`, testWorkspaceID)
	})
}

func labelIssue(t *testing.T, issueID, name string) {
	t.Helper()
	var labelID string
	dbfx.QueryRow(t, `INSERT INTO issue_label (workspace_id, resource_type, name, color) VALUES ($1, 'issue', $2, '#000000') RETURNING id::text`,
		testWorkspaceID, name+" "+workflowTestSuffix()).Scan(&labelID)
	// The label name is the capability key, so store it exactly.
	dbfx.Exec(t, `UPDATE issue_label SET name = $2 WHERE id = $1`, labelID, name)
	dbfx.Exec(t, `INSERT INTO issue_to_label (issue_id, label_id) VALUES ($1, $2)`, issueID, labelID)
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM issue_label WHERE id = $1`, labelID) })
}

func TestAuthorHandler_CapabilityLabelRoutesToTheCapableAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.routeWithCapabilities(t, c.authorID, map[string]string{"needs:postgres": c.otherAuthor})
	issueID := c.issue(t)
	labelIssue(t, issueID, "needs:postgres")

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	if _, typ, id := issueStatusAndAssignee(t, issueID); typ != "agent" || id != c.otherAuthor {
		t.Fatalf("assignee = (%s, %s), want the needs:postgres author %s, not the default %s", typ, id, c.otherAuthor, c.authorID)
	}
}

func TestAuthorHandler_NoCapabilityLabelKeepsTheDefaultAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.routeWithCapabilities(t, c.authorID, map[string]string{"needs:postgres": c.otherAuthor})
	issueID := c.issue(t)

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	if _, _, id := issueStatusAndAssignee(t, issueID); id != c.authorID {
		t.Fatalf("assignee = %s, want the default author %s", id, c.authorID)
	}
}

func TestAuthorHandler_UnmappedCapabilityFailsClosedWithAReason(t *testing.T) {
	c := newAuthorCase(t)
	c.routeWithCapabilities(t, c.authorID, map[string]string{"needs:postgres": c.otherAuthor})
	issueID := c.issue(t)
	labelIssue(t, issueID, "needs:gpu")

	resp := updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusConflict)

	if !strings.Contains(resp.Text(), "no eligible runtime for capability needs:gpu") {
		t.Fatalf("body %q does not name the missing capability", resp.Text())
	}
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "todo" || id == c.authorID {
		t.Fatalf("issue = (%s, %s); it must keep its status and not route to the default author", status, id)
	}
}
