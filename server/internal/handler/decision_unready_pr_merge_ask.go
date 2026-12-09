package handler

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/multica-ai/multica/server/internal/decisiontx"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const unreadyPRMergeAskFix = "a person is asked to merge only a PR that is open, not draft, with required checks green and an independent review PASS. Run `gh pr ready <pr>` and fix failing checks first; the agent lands a non-default-branch PR itself (CHE-4869)"

// unreadyPRMergeAsk (CHE-12075) names the linked GitHub PRs a merge ask points
// at that are not ready for a human to merge: draft, or checks failing. The ask
// is a plain decision (not an action) whose question reads as a merge/review
// ask (questionMatchesPreMergePRReview) and names one of the PRs, or names none
// and so covers every linked PR. Pure: callers pass the linked PR rows.
func unreadyPRMergeAsk(question string, linked []db.GithubPullRequest) []string {
	open := make([]db.GithubPullRequest, 0, len(linked))
	for _, pr := range linked {
		if pr.State == "open" || pr.State == "draft" {
			open = append(open, pr)
		}
	}
	if len(open) == 0 || !questionMatchesPreMergePRReview(question, open) {
		return nil
	}
	lower := strings.ToLower(question)
	named := make([]db.GithubPullRequest, 0, len(open))
	for _, pr := range open {
		num := fmt.Sprintf("%d", pr.PrNumber)
		if strings.Contains(lower, "#"+num) || strings.Contains(lower, "/pull/"+num) || pr.HtmlUrl != "" && strings.Contains(lower, strings.ToLower(pr.HtmlUrl)) {
			named = append(named, pr)
		}
	}
	if len(named) == 0 {
		named = open
	}
	var problems []string
	for _, pr := range named {
		ref := fmt.Sprintf("%s/%s#%d", pr.RepoOwner, pr.RepoName, pr.PrNumber)
		switch {
		case pr.State == "draft":
			problems = append(problems, ref+" is a draft")
		case pr.ChecksRollupState.Valid && (pr.ChecksRollupState.String == "failure" || pr.ChecksRollupState.String == "error"):
			problems = append(problems, ref+" has failing checks")
		}
	}
	return problems
}

// refuseUnreadyPRMergeAsk refuses a human merge ask on a draft or failing PR
// linked to the issue. Actions, proposals and batches are the approval-gated
// path and are not read.
func (handler *Handler) refuseUnreadyPRMergeAsk(ctx context.Context, issue db.Issue, input decisionRequestInput) error {
	if input.Action != nil || input.Proposal != nil || input.Batch != nil || input.Kind == decisiontx.KindAction {
		return nil
	}
	question := input.Ask
	if input.Parsed != nil && strings.TrimSpace(input.Parsed.Decision) != "" {
		question = input.Parsed.Decision
	}
	linked, err := handler.Queries.ListIssueLinkedPullRequestStates(ctx, issue.ID)
	if err != nil || len(linked) == 0 {
		return err
	}
	rows := make([]db.GithubPullRequest, 0, len(linked))
	for _, l := range linked {
		if l.Provider != "github" {
			continue
		}
		pr, err := handler.Queries.GetGitHubPullRequestByID(ctx, l.ID)
		if err != nil {
			continue
		}
		rows = append(rows, pr)
	}
	if problems := unreadyPRMergeAsk(question, rows); len(problems) > 0 {
		return decisionIntentRefusal{http.StatusUnprocessableEntity, "this asks a person to merge a PR that is not ready (" + strings.Join(problems, "; ") + "); " + unreadyPRMergeAskFix}
	}
	return nil
}
