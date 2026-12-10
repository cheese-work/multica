package handler

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestUnreadyPRMergeAsk(t *testing.T) {
	pr := func(n int32, state, checks string) db.GithubPullRequest {
		return db.GithubPullRequest{RepoOwner: "o", RepoName: "r", PrNumber: n, State: state,
			ChecksRollupState: pgtype.Text{String: checks, Valid: checks != ""}}
	}
	prr := func(n int32, state, checks, review string) db.GithubPullRequest {
		p := pr(n, state, checks)
		p.ReviewState = review
		return p
	}
	cases := []struct {
		name     string
		question string
		class    string
		linked   []db.GithubPullRequest
		want     int
	}{
		{"draft PR named in merge ask", "Please merge PR #11 now", "", []db.GithubPullRequest{pr(11, "draft", "")}, 1},
		{"failing checks", "Please merge PR #11", "", []db.GithubPullRequest{prr(11, "open", "failure", "approved")}, 1},
		{"pending checks fail closed", "Please merge PR #11", "", []db.GithubPullRequest{prr(11, "open", "pending", "approved")}, 1},
		{"unknown checks fail closed", "Please merge PR #11", "", []db.GithubPullRequest{prr(11, "open", "", "approved")}, 1},
		{"no review PASS", "Please merge PR #11", "", []db.GithubPullRequest{prr(11, "open", "success", "")}, 1},
		{"closed PR", "Please merge PR #11", "", []db.GithubPullRequest{prr(11, "closed", "success", "approved")}, 1},
		{"unlinked PR URL cannot be verified", "Please merge https://github.com/o/r/pull/99", "", []db.GithubPullRequest{prr(11, "open", "success", "approved")}, 1},
		{"ready PR passes", "Please merge PR #11", "", []db.GithubPullRequest{prr(11, "open", "success", "approved")}, 0},
		{"deploy class is not a merge ask", "Approve deploy of PR #11", "deploy", []db.GithubPullRequest{pr(11, "draft", "")}, 0},
		{"merged PR is moot", "Do you accept PR #11 for merge", "", []db.GithubPullRequest{pr(11, "merged", "")}, 0},
		{"unrelated question passes", "Which color should the button be?", "", []db.GithubPullRequest{pr(11, "draft", "")}, 0},
		{"only the named PR is judged", "Please merge PR #12", "", []db.GithubPullRequest{pr(11, "draft", ""), prr(12, "open", "success", "approved")}, 0},
		{"unnamed pr covers every open PR", "Final review of the PR: approve to merge", "", []db.GithubPullRequest{pr(11, "draft", "")}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := unreadyPRMergeAsk(tc.question, tc.class, tc.linked, nil); len(got) != tc.want {
				t.Fatalf("problems = %v, want %d", got, tc.want)
			}
		})
	}
}
