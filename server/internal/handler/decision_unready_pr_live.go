package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// livePRState is what GitHub says now about a PR a merge ask names (CHE-12075).
// The stored snapshot can be stale; the guard checks this before a person is
// asked to merge.
type livePRState struct {
	State    string
	Draft    bool
	HeadSHA  string
	ChecksOK bool
	Checks   string // why ChecksOK is false
}

// probeLivePR reads the PR and the check runs of its head over the GitHub API.
// Any read failure is an error: the guard fails closed.
func probeLivePR(ctx context.Context, client *http.Client, token, apiBase string, pr db.GithubPullRequest) (livePRState, error) {
	repoPath := fmt.Sprintf("%s/repos/%s/%s", strings.TrimRight(apiBase, "/"), url.PathEscape(pr.RepoOwner), url.PathEscape(pr.RepoName))
	var details ghPullDetails
	if err := ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repoPath, pr.PrNumber), nil, &details); err != nil {
		return livePRState{}, fmt.Errorf("get pr: %w", err)
	}
	live := livePRState{State: details.State, Draft: details.Draft, HeadSHA: details.Head.SHA}
	if live.HeadSHA == "" {
		return live, errors.New("live pr has no head sha")
	}
	var runs struct {
		TotalCount int `json:"total_count"`
		CheckRuns  []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	if err := ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s/commits/%s/check-runs?per_page=100", repoPath, live.HeadSHA), nil, &runs); err != nil {
		return live, fmt.Errorf("get check runs: %w", err)
	}
	live.ChecksOK, live.Checks = true, ""
	switch {
	case runs.TotalCount > len(runs.CheckRuns):
		live.ChecksOK, live.Checks = false, "more check runs than one page; cannot verify"
	case len(runs.CheckRuns) == 0:
		live.ChecksOK, live.Checks = false, "no check runs on the head"
	}
	for _, run := range runs.CheckRuns {
		if run.Status != "completed" {
			live.ChecksOK, live.Checks = false, run.Name+" is "+run.Status
			break
		}
		switch run.Conclusion {
		case "success", "neutral", "skipped":
		default:
			live.ChecksOK, live.Checks = false, run.Name+" is "+run.Conclusion
		}
		if !live.ChecksOK {
			break
		}
	}
	return live, nil
}

// probeLivePRViaApp mints a short-lived installation token for the PR's repo.
func probeLivePRViaApp(ctx context.Context, pr db.GithubPullRequest) (livePRState, error) {
	appJWT, err := signGitHubAppJWT(time.Now())
	if err != nil {
		return livePRState{}, fmt.Errorf("sign github app jwt: %w", err)
	}
	if appJWT == "" {
		return livePRState{}, errors.New("github app credentials not configured")
	}
	token, err := createRepositoryInstallationToken(ctx, appJWT, pr.InstallationID, pr.RepoOwner, pr.RepoName)
	if err != nil {
		return livePRState{}, fmt.Errorf("create repo installation token: %w", err)
	}
	client := &http.Client{Timeout: 20 * time.Second}
	defer revokeGitHubInstallationToken(client, token)
	return probeLivePR(ctx, client, token, githubAPIBase, pr)
}

// liveMergeAskProblems is the live half of the guard for one PR the snapshot
// calls ready: GitHub's open/draft/head/check state now, and an independent
// cross-lab PASS on the exact live head. Every failure to verify is a problem.
func (handler *Handler) liveMergeAskProblems(ctx context.Context, issue db.Issue, pr db.GithubPullRequest) []string {
	ref := fmt.Sprintf("%s/%s#%d", pr.RepoOwner, pr.RepoName, pr.PrNumber)
	probe := handler.livePRProbe
	if probe == nil {
		probe = probeLivePRViaApp
	}
	live, err := probe(ctx, pr)
	if err != nil {
		return []string{ref + " live GitHub state could not be read (" + err.Error() + ")"}
	}
	var problems []string
	switch {
	case live.State != "open":
		problems = append(problems, ref+" is "+live.State+" on GitHub, not open")
	case live.Draft:
		problems = append(problems, ref+" is a draft on GitHub")
	}
	if pr.HeadSha != "" && live.HeadSHA != pr.HeadSha {
		problems = append(problems, ref+" head moved on GitHub ("+live.HeadSHA+"); the stored state is stale")
	}
	if !live.ChecksOK {
		problems = append(problems, ref+" checks are not green on GitHub ("+live.Checks+")")
	}
	pass := handler.livePRPass
	if pass == nil {
		pass = func(ctx context.Context, issue db.Issue, pr db.GithubPullRequest, head string) bool {
			_, ok := handler.verifiedCrossLabPassOnHead(ctx, issue, db.ListPullRequestsByIssueRow{RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, PrNumber: pr.PrNumber}, head)
			return ok
		}
	}
	if !pass(ctx, issue, pr, live.HeadSHA) {
		problems = append(problems, ref+" has no independent review PASS on the exact head "+live.HeadSHA)
	}
	return problems
}
