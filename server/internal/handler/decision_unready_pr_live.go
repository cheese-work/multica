package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/ghstack"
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
	// StackBlocker is one line naming the first unhealthy ancestor on the base
	// chain when the PR does not target the default branch (CHE-12593).
	StackBlocker string
}

// maxStackWalk bounds the live ancestor walk; a deeper chain is refused, never
// truncated.
const maxStackWalk = 30

// headChecks is the check state of one commit.
type headChecks struct {
	OK      bool
	Why     string
	Results []ghstack.CheckResult
}

// readHeadChecks reads the check runs and commit statuses of sha. Skipped and
// neutral runs do not fail the general verdict, but never satisfy a required
// check (see ghstack.RequiredCheckProblems).
func readHeadChecks(ctx context.Context, client *http.Client, token, repoPath, sha string) (headChecks, error) {
	var runs struct {
		TotalCount int `json:"total_count"`
		CheckRuns  []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	if err := ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s/commits/%s/check-runs?per_page=100", repoPath, sha), nil, &runs); err != nil {
		return headChecks{}, fmt.Errorf("get check runs: %w", err)
	}
	hc := headChecks{OK: true}
	fail := func(why string) {
		if hc.OK {
			hc.OK, hc.Why = false, why
		}
	}
	switch {
	case runs.TotalCount > len(runs.CheckRuns):
		fail("more check runs than one page; cannot verify")
	case len(runs.CheckRuns) == 0:
		fail("no check runs on the head")
	}
	for _, run := range runs.CheckRuns {
		done := run.Status == "completed"
		hc.Results = append(hc.Results, ghstack.CheckResult{Name: run.Name, Done: done, Conclusion: run.Conclusion})
		if !done {
			fail(run.Name + " is " + run.Status)
			continue
		}
		switch run.Conclusion {
		case "success", "neutral", "skipped":
		default:
			fail(run.Name + " is " + run.Conclusion)
		}
	}
	// Commit statuses (legacy contexts) are a separate list from check runs: a
	// passing check run does not make a failing or pending status green.
	var combined struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
		Statuses   []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	if err := ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s/commits/%s/status?per_page=100", repoPath, sha), nil, &combined); err != nil {
		return hc, fmt.Errorf("get commit status: %w", err)
	}
	if combined.TotalCount > len(combined.Statuses) {
		fail("more commit statuses than one page; cannot verify")
	}
	if combined.TotalCount > 0 && combined.State != "success" {
		fail("commit status is " + combined.State)
	}
	for _, status := range combined.Statuses {
		hc.Results = append(hc.Results, ghstack.CheckResult{Name: status.Context, Done: status.State != "pending", Conclusion: status.State})
	}
	return hc, nil
}

// readRequiredContexts is the union of the status checks that branch protection
// and Rulesets both require on branch. A 404 on either source means that
// source requires nothing; any other read failure fails closed.
func readRequiredContexts(ctx context.Context, client *http.Client, token, repoPath, branch string) ([]string, error) {
	var names []string
	var classic struct {
		Contexts []string `json:"contexts"`
		Checks   []struct {
			Context string `json:"context"`
		} `json:"checks"`
	}
	err := ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s/branches/%s/protection/required_status_checks", repoPath, url.PathEscape(branch)), nil, &classic)
	switch {
	case err == nil:
		names = append(names, classic.Contexts...)
		for _, c := range classic.Checks {
			names = append(names, c.Context)
		}
	case strings.Contains(err.Error(), "status 404"):
	default:
		return nil, fmt.Errorf("get required checks: %w", err)
	}
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			Checks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	err = ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s/rules/branches/%s", repoPath, url.PathEscape(branch)), nil, &rules)
	switch {
	case err == nil:
		for _, r := range rules {
			if r.Type != "required_status_checks" {
				continue
			}
			for _, c := range r.Parameters.Checks {
				names = append(names, c.Context)
			}
		}
	case strings.Contains(err.Error(), "status 404"):
	default:
		return nil, fmt.Errorf("get branch rules: %w", err)
	}
	return names, nil
}

// readStackBlocker walks the base chain of a PR that targets a non-default
// branch over the GitHub API and names the first unhealthy ancestor. It reads
// the chain by head branch, so PRs outside native stacks are covered.
//
// Each ancestor owes the same checks the PR owes: the default branch's required
// contexts plus those of the branch the ancestor targets, each with `success`
// on the ancestor's exact head. Mergeability that GitHub has not computed yet
// ("unknown", or empty) is unhealthy: unknown ancestor health fails closed.
func readStackBlocker(ctx context.Context, client *http.Client, token, repoPath, owner, def string, defRequired []string, n ghstack.PR) (string, error) {
	prs := []ghstack.PR{n}
	requiredByBranch := map[string][]string{}
	type listed struct {
		Number   int     `json:"number"`
		State    string  `json:"state"`
		MergedAt *string `json:"merged_at"`
		Head     struct {
			Ref  string `json:"ref"`
			Repo *struct {
				Fork bool `json:"fork"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	health := map[int]ghstack.Health{}
	seen := map[string]bool{n.Head: true}
	for base, depth := n.Base, 0; base != def; depth++ {
		if depth >= maxStackWalk {
			return fmt.Sprintf("base chain is deeper than %d PRs", maxStackWalk), nil
		}
		var found []listed
		q := url.Values{"state": {"all"}, "head": {owner + ":" + base}, "per_page": {"100"}}
		if err := ghDoJSON(ctx, client, token, http.MethodGet, repoPath+"/pulls?"+q.Encode(), nil, &found); err != nil {
			return "", fmt.Errorf("list prs by head %s: %w", base, err)
		}
		var open *listed
		for i, p := range found {
			state := ghstack.Closed
			switch {
			case p.State == "open":
				state = ghstack.Open
			case p.MergedAt != nil:
				state = ghstack.Merged
			}
			prs = append(prs, ghstack.PR{Number: p.Number, Head: p.Head.Ref, Base: p.Base.Ref, State: state, Fork: p.Head.Repo != nil && p.Head.Repo.Fork})
			if state == ghstack.Open && open == nil {
				open = &found[i]
			}
		}
		if open == nil || seen[open.Head.Ref] {
			break // Readiness names the missing, closed, merged or looping base
		}
		seen[open.Head.Ref] = true
		var d ghPullDetails
		if err := ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repoPath, open.Number), nil, &d); err != nil {
			return "", fmt.Errorf("get ancestor pr #%d: %w", open.Number, err)
		}
		hc, err := readHeadChecks(ctx, client, token, repoPath, d.Head.SHA)
		if err != nil {
			return "", fmt.Errorf("ancestor pr #%d: %w", open.Number, err)
		}
		ancestorBase := open.Base.Ref
		own, cached := requiredByBranch[ancestorBase]
		if !cached {
			if own, err = readRequiredContexts(ctx, client, token, repoPath, ancestorBase); err != nil {
				return "", fmt.Errorf("ancestor pr #%d: %w", open.Number, err)
			}
			requiredByBranch[ancestorBase] = own
		}
		h := ghstack.Health{Conflicting: d.MergeableState == "dirty", ChecksOK: hc.OK, ChecksWhy: hc.Why}
		if d.MergeableState == "" || d.MergeableState == "unknown" {
			h.Unknown = true
		}
		if problems := ghstack.RequiredCheckProblems(ghstack.SortedUnion(defRequired, own), hc.Results); len(problems) > 0 && h.ChecksOK {
			h.ChecksOK, h.ChecksWhy = false, strings.Join(problems, "; ")
		}
		health[open.Number] = h
		base = open.Base.Ref
	}
	return ghstack.Readiness(ghstack.Facts{N: n.Number, Default: def, PRs: prs}, health).Line(), nil
}

// probeLivePR reads the PR and the check runs of its head over the GitHub API.
// When the PR targets a non-default branch it also requires the default
// branch's required checks to have succeeded on the exact head and walks the
// base chain for an unhealthy ancestor. Any read failure is an error: the
// guard fails closed.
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
	hc, err := readHeadChecks(ctx, client, token, repoPath, live.HeadSHA)
	if err != nil {
		return live, err
	}
	live.ChecksOK, live.Checks = hc.OK, hc.Why
	fail := func(why string) {
		if live.ChecksOK {
			live.ChecksOK, live.Checks = false, why
		}
	}
	base := details.Base.Ref
	if base == "" {
		return live, nil
	}
	// Required contexts come from branch protection and Rulesets. A required
	// context with no success on the exact head is missing, whatever else is
	// green. A PR on a non-default base owes the default branch's checks too,
	// so a stacked layer cannot ride on a skipped or never-run core CI.
	def := pr.DefaultBranch
	if def == "" {
		var repo struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := ghDoJSON(ctx, client, token, http.MethodGet, repoPath, nil, &repo); err != nil {
			return live, fmt.Errorf("get default branch: %w", err)
		}
		def = repo.DefaultBranch
	}
	if def == "" {
		return live, errors.New("default branch unknown")
	}
	branches := []string{base}
	if base != def {
		branches = append(branches, def)
	}
	var lists [][]string
	var defRequired []string
	for _, branch := range branches {
		names, err := readRequiredContexts(ctx, client, token, repoPath, branch)
		if err != nil {
			return live, err
		}
		if branch == def {
			defRequired = names
		}
		lists = append(lists, names)
	}
	if problems := ghstack.RequiredCheckProblems(ghstack.SortedUnion(lists...), hc.Results); len(problems) > 0 {
		fail(strings.Join(problems, "; "))
	}
	if base != def {
		n := ghstack.PR{Number: int(pr.PrNumber), Head: details.Head.Ref, Base: base, State: ghstack.Open}
		blocker, err := readStackBlocker(ctx, client, token, repoPath, pr.RepoOwner, def, defRequired, n)
		if err != nil {
			return live, err
		}
		live.StackBlocker = blocker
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
	token, err := createRepositoryInstallationToken(ctx, appJWT, pr.InstallationID, pr.RepoOwner, pr.RepoName, nil)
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
	if live.StackBlocker != "" {
		problems = append(problems, ref+" is blocked by its stack: "+live.StackBlocker)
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
