package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// linkPullRequest links a PR with the given state and base branch to the issue.
func linkPullRequest(t *testing.T, issueID string, number int, state, baseRef string) {
	t.Helper()
	var prID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at, base_ref)
		VALUES ($1, 1, 'acme', 'widget', $2, 'feature', $3, 'https://example.test/pr', now(), now(), $4)
		RETURNING id`, testWorkspaceID, number, state, baseRef).Scan(&prID); err != nil {
		t.Fatalf("seed PR: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue_pull_request WHERE pull_request_id = $1`, prID)
		testPool.Exec(context.Background(), `DELETE FROM github_pull_request WHERE id = $1`, prID)
	})
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, issueID, prID)
}

// A feature PR that merged into release/x.y.z has landed. A card asking a person
// to merge release/x.y.z into the default branch to finish that issue is refused;
// a release issue (no PR merged into the branch) and any other ask pass.
func TestDecisionRequestRefusesReleaseIntegrationMergeAsk(test *testing.T) {
	const incident = "Should PR #30 (release/1.0.5 to main) be merged to main now?"
	for _, tc := range []struct {
		name, decision string
		prState        string
		prBase         string
		want, created  int
	}{
		{"merged into the same release branch is refused", incident, "merged", "release/1.0.5", http.StatusBadRequest, 0},
		{"merged into a release branch with the other case is refused", incident, "merged", "Release/1.0.5", http.StatusBadRequest, 0},
		{"release issue with no PR merged into the branch passes", incident, "open", "main", http.StatusCreated, 1},
		{"PR merged into another release branch passes", incident, "merged", "release/1.0.4", http.StatusCreated, 1},
		{"PR merged into a feature branch passes", incident, "merged", "feature/parent", http.StatusCreated, 1},
		{"unrelated ask on the same issue passes", "Publish the 1.0.5 app to the store?", "merged", "release/1.0.5", http.StatusCreated, 1},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newRequestCoreFixture(test, false)
			linkPullRequest(test, fixture.issueID, 30, tc.prState, tc.prBase)
			ask := fixture.structuredAsk()
			ask.Decision = tc.decision
			response := testutil.Call(test, testHandler.RequestDecision, fixture.artifactRequest(ask)).Want(tc.want)
			if tc.want == http.StatusBadRequest {
				if !strings.Contains(response.Text(), "release_integration_merge_ask") {
					test.Fatalf("body lacks the reason code: %s", response.Text())
				}
			}
			fixture.assertCounts(test, tc.created)
		})
	}
}

// The guard also reads a card whose merge question sits in an option label.
func TestDecisionRequestRefusesReleaseIntegrationMergeOption(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	linkPullRequest(test, fixture.issueID, 31, "merged", "release/1.0.5")
	ask := fixture.structuredAsk()
	ask.Options = []decisiontx.AskOption{testAskOption("Merge release/1.0.5 to main"), testAskOption("Wait")}
	ask.RecommendedOption, ask.Recommendation = "Merge release/1.0.5 to main", "Merge release/1.0.5 to main"
	testutil.Call(test, testHandler.RequestDecision, fixture.artifactRequest(ask)).Want(http.StatusBadRequest)
	fixture.assertCounts(test, 0)
}
