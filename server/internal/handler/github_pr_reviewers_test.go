package handler

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12340 (part 2 of CHE-12334): GET /api/github/pull-requests/reviewers
// returns the reviewer agents capability routing picks for a PR, of a lab other
// than the PR author's (RGS-1), or an explicit "provider diversity not
// satisfiable".

type reviewersTestBody struct {
	Repo      string `json:"repo"`
	PR        int    `json:"pr"`
	IssueID   string `json:"issue_id"`
	Attribute string `json:"attribute"`
	PRAuthor  *struct {
		AgentID string `json:"agent_id"`
		Lab     string `json:"lab"`
	} `json:"pr_author"`
	Reviewers []struct {
		AgentID   string `json:"agent_id"`
		AgentName string `json:"agent_name"`
		Lab       string `json:"lab"`
	} `json:"reviewers"`
}

// seedReviewersPR stores a PR linked to a feat issue, binds author as its author
// and routes the given reviewers for type feat.
func seedReviewersPR(t *testing.T, author string, reviewers ...string) (issueID string, query url.Values) {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	c := newReviewerCase(t, author, reviewers...)
	issueID = c.issue(t)
	prNumber := 92000 + int(time.Now().UnixNano()%1000)
	var prID string
	if err := testPool.QueryRow(context.Background(), `INSERT INTO github_pull_request
		(workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at, head_sha)
		VALUES ($1, 1, 'acme', 'widget', $2, 'reviewers PR', 'open', 'https://example.test/pr', now(), now(), $3)
		RETURNING id::text`, testWorkspaceID, prNumber, signersTestHead).Scan(&prID); err != nil {
		t.Fatalf("seed PR: %v", err)
	}
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, issueID, prID)
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{github_review_authors}',
		jsonb_build_object('acme/widget#' || $2::text, $3::text)) WHERE id = $1`, testWorkspaceID, strconv.Itoa(prNumber), author)
	t.Cleanup(func() {
		ctx := context.Background()
		testPool.Exec(ctx, `DELETE FROM issue_pull_request WHERE pull_request_id = $1`, prID)
		testPool.Exec(ctx, `DELETE FROM github_pull_request WHERE id = $1`, prID)
	})
	return issueID, url.Values{"repo": {"acme/widget"}, "pr": {strconv.Itoa(prNumber)}, "issue": {issueID}}
}

func TestGetPullRequestReviewersReturnsAReviewerOfAnotherLab(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	issueID, q := seedReviewersPR(t, author, sameLab, openai)

	var got reviewersTestBody
	getReviewers(t, q).Want(http.StatusOK).JSON(&got)

	if got.IssueID != issueID || got.PRAuthor == nil || got.PRAuthor.AgentID != author || got.PRAuthor.Lab != "anthropic" {
		t.Fatalf("body = %+v, want issue %s and the anthropic author %s", got, issueID, author)
	}
	if len(got.Reviewers) != 1 || got.Reviewers[0].AgentID != openai || got.Reviewers[0].Lab != "openai" {
		t.Fatalf("reviewers = %+v, want only the openai reviewer %s", got.Reviewers, openai)
	}
}

func TestGetPullRequestReviewersSaysProviderDiversityNotSatisfiable(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	_, q := seedReviewersPR(t, author, sameLab)

	rec := getReviewers(t, q).Want(http.StatusConflict)
	body := rec.Text()
	if !strings.Contains(body, "provider diversity not satisfiable") || !strings.Contains(body, `"provider_diversity_not_satisfiable"`) {
		t.Fatalf("body = %s, want the explicit provider diversity refusal and its code", body)
	}
}

func TestGetPullRequestReviewersIs404WhenThePRIsNotStoredAnd409WhenNotLinked(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	_, q := seedReviewersPR(t, author, openai)

	missing := url.Values{"repo": {"acme/other"}, "pr": q["pr"], "issue": q["issue"]}
	getReviewers(t, missing).Want(http.StatusNotFound)

	unlinked := dbfx.Issue(t, "feat(workflow): unlinked "+workflowTestSuffix())
	q.Set("issue", unlinked)
	getReviewers(t, q).Want(http.StatusConflict)
}

func TestGetPullRequestReviewersRejectsABadRepoPrOrMissingIssue(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for name, q := range map[string]url.Values{
		"repo without slash": {"repo": {"widget"}, "pr": {"1"}, "issue": {"CHE-1"}},
		"pr zero":            {"repo": {"a/b"}, "pr": {"0"}, "issue": {"CHE-1"}},
		"issue missing":      {"repo": {"a/b"}, "pr": {"1"}},
	} {
		t.Run(name, func(t *testing.T) { getReviewers(t, q).Want(http.StatusBadRequest) })
	}
}

func getReviewers(t *testing.T, q url.Values) *testutil.Response {
	t.Helper()
	return testutil.Call(t, testHandler.GetPullRequestReviewers, newRequest(http.MethodGet, "/api/github/pull-requests/reviewers?"+q.Encode(), nil))
}
