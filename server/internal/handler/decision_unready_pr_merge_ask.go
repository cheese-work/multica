package handler

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const unreadyPRMergeAskFix = "a person is asked to merge only a PR that is open, not draft, with required checks green and an independent review PASS. Run `gh pr ready <pr>` and fix failing checks first; the agent lands a non-default-branch PR itself (CHE-4869)"

// unreadyPRMergeAsk (CHE-12075) names the problems of the PRs a merge ask
// points at. The ask must read as a merge/review ask (questionMatchesPreMergePRReview)
// over the issue's linked GitHub PRs. A PR is ready only when it is open, not
// draft, its checks rollup is success and its review state is approved; any
// other value, including empty (unknown), is a problem: the guard fails closed.
// A GitHub PR URL in the ask that no linked PR matches cannot be verified and
// is a problem too. Pure: callers pass the linked PR rows.
func unreadyPRMergeAsk(question, class string, linked []db.GithubPullRequest, live func(db.GithubPullRequest) []string) []string {
	probe := question
	if pullURLInAsk.MatchString(strings.ToLower(question)) {
		probe += " pr" // a pull URL makes it a PR ask
	}
	if !questionMatchesPreMergePRReview(probe, linked) {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(class)) {
	case "deploy", "irreversible", "spend", "publish":
		return nil // not a merge ask: the card is about something else (CHE-12075)
	}
	lower := strings.ToLower(question)
	var problems []string
	for _, m := range pullURLInAsk.FindAllString(lower, -1) {
		known := false
		for _, pr := range linked {
			if pr.HtmlUrl != "" && strings.EqualFold(pr.HtmlUrl, m) {
				known = true
			}
		}
		if !known {
			problems = append(problems, m+" is not linked to this issue, so its state cannot be verified")
		}
	}
	named := make([]db.GithubPullRequest, 0, len(linked))
	for _, pr := range linked {
		num := fmt.Sprintf("%d", pr.PrNumber)
		if strings.Contains(lower, "#"+num) || strings.Contains(lower, "/pull/"+num) || pr.HtmlUrl != "" && strings.Contains(lower, strings.ToLower(pr.HtmlUrl)) {
			named = append(named, pr)
		}
	}
	if len(named) == 0 {
		for _, pr := range linked {
			if pr.State == "open" || pr.State == "draft" {
				named = append(named, pr)
			}
		}
	}
	for _, pr := range named {
		ref := fmt.Sprintf("%s/%s#%d", pr.RepoOwner, pr.RepoName, pr.PrNumber)
		switch {
		case pr.State == "draft":
			problems = append(problems, ref+" is a draft")
		case pr.State == "merged":
			// already landed: the ask is moot and pre-merge settlement withdraws it
		case pr.State != "open":
			problems = append(problems, ref+" is "+pr.State+", not open")
		case pr.ChecksRollupState.String != "success":
			problems = append(problems, ref+" checks are not green")
		case pr.ReviewState != "approved":
			problems = append(problems, ref+" has no independent review PASS")
		case live != nil:
			// The snapshot says ready: GitHub's live state decides.
			problems = append(problems, live(pr)...)
		}
	}
	return problems
}

var pullURLInAsk = regexp.MustCompile(`https?://github\.com/[^\s/]+/[^\s/]+/pull/\d+`)

// refuseUnreadyPRMergeAsk refuses a human merge ask on a draft or failing PR
// linked to the issue. Every ask path is read, actions and proposals included.
func (handler *Handler) refuseUnreadyPRMergeAsk(ctx context.Context, issue db.Issue, input decisionRequestInput) error {
	question := input.Ask
	if input.Parsed != nil && strings.TrimSpace(input.Parsed.Decision) != "" {
		question = input.Parsed.Decision
	}
	linked, err := handler.Queries.ListIssueLinkedPullRequestStates(ctx, issue.ID)
	if err != nil {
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
	if problems := unreadyPRMergeAsk(question, input.EscalationClass, rows, func(pr db.GithubPullRequest) []string {
		return handler.liveMergeAskProblems(ctx, issue, pr)
	}); len(problems) > 0 {
		return decisionIntentRefusal{http.StatusUnprocessableEntity, "this asks a person to merge a PR that is not ready (" + strings.Join(problems, "; ") + "); " + unreadyPRMergeAskFix}
	}
	return nil
}
