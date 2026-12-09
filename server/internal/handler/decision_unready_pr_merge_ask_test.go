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
	cases := []struct {
		name     string
		question string
		linked   []db.GithubPullRequest
		want     int
	}{
		{"draft PR named in merge ask", "Please merge PR #11 now", []db.GithubPullRequest{pr(11, "draft", "")}, 1},
		{"failing checks", "Please merge PR #11", []db.GithubPullRequest{pr(11, "open", "failure")}, 1},
		{"ready PR passes", "Please merge PR #11", []db.GithubPullRequest{pr(11, "open", "success")}, 0},
		{"unrelated question passes", "Which color should the button be?", []db.GithubPullRequest{pr(11, "draft", "")}, 0},
		{"only the named PR is judged", "Please merge PR #12", []db.GithubPullRequest{pr(11, "draft", ""), pr(12, "open", "success")}, 0},
		{"unnamed pr covers every open PR", "Final review of the PR: approve to merge", []db.GithubPullRequest{pr(11, "draft", "")}, 1},
		{"merged PR is out of scope", "merge PR #11", []db.GithubPullRequest{pr(11, "merged", "")}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := unreadyPRMergeAsk(tc.question, tc.linked); len(got) != tc.want {
				t.Fatalf("problems = %v, want %d", got, tc.want)
			}
		})
	}
}
