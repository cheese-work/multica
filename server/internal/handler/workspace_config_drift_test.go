package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12670: the drift report flags an author that is also an override target.
func TestLintConfigDrift_AuthorAlsoOverrideTarget(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	dbfx.Exec(t, `UPDATE workspace SET settings = coalesce(settings, '{}'::jsonb) || jsonb_build_object('background_agents', jsonb_build_object('routing', jsonb_build_object('agent_id', $2::text, 'overrides', jsonb_build_object('bf3f7c66-956c-406b-9f21-9ffb64d61215:need_decision', $3::text)))) WHERE id = $1`, testWorkspaceID, c.person, c.authorID)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'background_agents' WHERE id = $1`, testWorkspaceID)
	})

	var out ConfigDriftResponse
	testutil.Call(t, testHandler.LintConfigDrift, workflowRequest("GET", "/api/issue-workflows/drift", nil)).Want(http.StatusOK).JSON(&out)

	for _, f := range out.Findings {
		if f.Rule == "WFD01" && strings.Contains(f.Message, c.authorID) {
			return
		}
	}
	t.Fatalf("no WFD01 for %s in %+v", c.authorID, out.Findings)
}
