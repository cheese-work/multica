package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/guard"
)

// PRRequest is one own-PR operation (plan 3.2, broker item 6). The head is
// always the run's task branch: Repo and Head are only what a `gh` call named,
// and a value that is not the pinned repository or task branch is refused. Merge is MergeRequest, a separate
// operation (merge.go); there is no review or settings operation. Close ends the PR unmerged.
type PRRequest struct {
	Op     string  `json:"op"` // create, edit, ready, draft, comment, close
	Number int     `json:"number,omitempty"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
	Base   string  `json:"base,omitempty"` // create only
	Draft  bool    `json:"draft,omitempty"`
	Repo   string  `json:"repo,omitempty"` // owner/repo named by gh -R; must be the pinned slug
	Head   string  `json:"head,omitempty"` // create only; must be the pinned task branch
}

// PRResult names the PR an operation touched.
type PRResult struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	// Note is a plain-words caveat on a success, for the caller to show; empty
	// when there is none. A ready answer sets it when commit statuses were not read.
	Note string `json:"note,omitempty"`
}

type ghPR struct {
	Number  int    `json:"number"`
	NodeID  string `json:"node_id"`
	HTMLURL string `json:"html_url"`
	Draft   bool   `json:"draft"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
	Title   string `json:"title"`
	Head    struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			ID int64 `json:"id"`
		} `json:"repo"`
	} `json:"head"`
}

func (b *Broker) handlePR(w http.ResponseWriter, r *http.Request) {
	if b.tokens == nil {
		http.Error(w, "this run has no GitHub access", http.StatusNotImplemented)
		return
	}
	pin, pinned := b.snapshotPin()
	if !pinned {
		http.Error(w, errUnpinned().Error(), http.StatusForbidden)
		return
	}
	var req PRRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	// A request that names a repository acts on that repository's pin when the
	// run has one; any other name falls to the first pin, whose check refuses it.
	if p, ok := b.pinForSlug(req.Repo); ok {
		pin = p
	}
	began := time.Now()
	res, status, err := b.prOp(r.Context(), pin, req)
	b.log.Info("broker pr", "repo", pin.Repo, "op", req.Op, "number", res.Number, "status", status, "elapsed", time.Since(began), "error", err)
	if err != nil {
		writeRefusal(w, err, status, pin.OnRateLimited)
		return
	}
	_ = json.NewEncoder(w).Encode(res)
}

// check refuses what the broker will never do, before any token exists.
func (b *Broker) check(pin Pin, req PRRequest) (int, error) {
	bad := func(format string, a ...any) (int, error) { return http.StatusBadRequest, fmt.Errorf(format, a...) }
	if req.Op != "create" && (req.Base != "" || req.Draft || req.Head != "") {
		return bad("base, head and draft apply to create only")
	}
	if req.Repo != "" && !strings.EqualFold(req.Repo, pin.Slug) {
		return http.StatusForbidden, fmt.Errorf("repository %q is not this run's repository %q: the broker acts only on %s; drop --repo/-R or pass it as %s", req.Repo, pin.Slug, pin.Slug, pin.Slug)
	}
	if branch := strings.TrimPrefix(pin.Ref, "refs/heads/"); req.Head != "" && strings.TrimPrefix(req.Head, "refs/heads/") != branch {
		return http.StatusForbidden, fmt.Errorf("head %q is not this run's task branch %q: the broker always opens the PR from %s; drop --head/-H or pass it as %s", req.Head, branch, branch, branch)
	}
	switch req.Op {
	case "create":
		if req.Title == nil || *req.Title == "" {
			return bad("create needs a title")
		}
		if req.Number != 0 {
			return bad("create takes no number")
		}
		for _, base := range pin.Bases {
			if req.Base == base {
				return 0, nil
			}
		}
		return http.StatusForbidden, fmt.Errorf("base %q is not one of %v", req.Base, pin.Bases)
	case "edit", "ready", "draft", "comment", "close":
		if req.Number <= 0 {
			return bad("%s needs a PR number", req.Op)
		}
		switch {
		case req.Op == "edit" && req.Title == nil && req.Body == nil:
			return bad("edit needs a title or a body")
		case req.Op == "comment" && (req.Body == nil || *req.Body == ""):
			return bad("comment needs a body")
		case req.Op != "edit" && req.Title != nil, (req.Op == "ready" || req.Op == "draft" || req.Op == "close") && req.Body != nil:
			return bad("%s takes no title or body of that kind", req.Op)
		}
		return 0, nil
	}
	return bad("unknown op %q: only create, edit, ready, draft, comment and close exist", req.Op)
}

// PRPermissions returns the GitHub installation token permissions the broker
// requests for a PR operation. Exported so server token-scope tests verify
// every broker-requested permission set against the handler's allowlist.
func PRPermissions(op string) map[string]string {
	perms := map[string]string{"contents": "write", "pull_requests": "write"}
	if op == "ready" {
		perms["checks"] = "read" // the ready gate reads the PR's check results
	}
	return perms
}

func (b *Broker) prOp(parent context.Context, pin Pin, req PRRequest) (res PRResult, status int, err error) {
	if status, err = b.check(pin, req); err != nil {
		return res, status, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.activate(pin)
	in, _ := json.Marshal(req)
	op, status, err := b.authorize(parent, inputHash("pr", pin.Repo, pin.Ref, string(in)))
	if err != nil {
		return res, status, err
	}
	defer func() { b.finish(op, err) }()
	g, status, err := b.mintWith(parent, PRPermissions(req.Op))
	if err != nil {
		return res, status, err
	}
	defer b.revoke(g)
	ctx, cancel := context.WithTimeout(parent, pin.deadline())
	defer cancel()

	repo := "/repos/" + pin.Slug
	var pr ghPR
	if req.Op == "create" {
		if err := b.write(op); err != nil {
			return res, http.StatusForbidden, err
		}
		in := map[string]any{"title": tagged(*req.Title, pin.Ref), "head": strings.TrimPrefix(pin.Ref, "refs/heads/"), "base": req.Base, "draft": req.Draft}
		if req.Body != nil {
			in["body"] = *req.Body
		}
		if status, err = b.gh(ctx, g, http.MethodPost, repo+"/pulls", in, &pr); err != nil {
			return res, status, err
		}
		return PRResult{Number: pr.Number, URL: pr.HTMLURL}, http.StatusOK, nil
	}

	// Anything but create must prove the PR belongs to this run's issue: its head
	// is the task branch of the task repository, or a task branch of the same
	// issue left by an earlier run.
	pulls := fmt.Sprintf("%s/pulls/%d", repo, req.Number)
	if status, err = b.gh(ctx, g, http.MethodGet, pulls, nil, &pr); err != nil {
		return res, status, err
	}
	if !closableBy(pin, req.Op, pr) {
		return res, http.StatusForbidden, errors.New("that PR is not this run's own or another run's PR of the same issue")
	}
	res = PRResult{Number: pr.Number, URL: pr.HTMLURL}
	if err := b.write(op); err != nil {
		return res, http.StatusForbidden, err
	}
	switch req.Op {
	case "edit":
		in := map[string]any{}
		if req.Title != nil {
			in["title"] = tagged(*req.Title, pin.Ref)
		}
		if req.Body != nil {
			in["body"] = *req.Body
		}
		status, err = b.gh(ctx, g, http.MethodPatch, pulls, in, nil)
	case "close": // state only: closing never merges
		status, err = b.gh(ctx, g, http.MethodPatch, pulls, map[string]any{"state": "closed"}, nil)
	case "comment":
		status, err = b.gh(ctx, g, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", repo, req.Number), map[string]any{"body": *req.Body}, nil)
	case "ready", "draft": // REST has no endpoint for either; GraphQL does
		mutation := "markPullRequestReadyForReview"
		if req.Op == "draft" {
			mutation = "convertPullRequestToDraft"
		} else {
			var note string
			if status, note, err = b.readyGate(ctx, g, pr.NodeID); err != nil {
				return res, status, err
			}
			res.Note = note
		}
		var out struct {
			Data   json.RawMessage            `json:"data"`
			Errors []struct{ Message string } `json:"errors"`
		}
		status, err = b.gh(ctx, g, http.MethodPost, "/graphql", map[string]any{
			"query":     "mutation($id: ID!) { " + mutation + "(input: {pullRequestId: $id}) { pullRequest { id } } }",
			"variables": map[string]string{"id": pr.NodeID},
		}, &out)
		if err == nil {
			status, err = http.StatusBadGateway, readyOutcome(mutation, out.Data, len(out.Errors) > 0)
		}
	}
	if err != nil {
		return res, status, err
	}
	return res, http.StatusOK, nil
}

// readyQuery reads what the ready gate needs in one call: the merge state and
// the latest commit's check results, each marked required or not for this PR.
const readyQuery = `query($id: ID!, $after: String) { node(id: $id) { ... on PullRequest { mergeable commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100, after: $after) { pageInfo { hasNextPage endCursor } nodes {
  __typename
  ... on CheckRun { name conclusion isRequired(pullRequestId: $id) }
  ... on StatusContext { context state isRequired(pullRequestId: $id) }
} } } } } } } } }`

// readyMaxPages bounds how many pages of check results the gate reads; past
// it the gate fails closed rather than pass a PR it has not fully inspected.
const readyMaxPages = 50

// readyGate refuses to mark a PR ready for review when it is CONFLICTING or a
// required check has already failed. A pending, missing or non-required check
// never blocks: checks that run after ready must not hold it back. The gate
// fails closed when GitHub's answer cannot be read, so the caller retries.
// It reads every page of check results, so a failure past the first page is seen.
//
// A token without statuses: read makes GitHub answer FORBIDDEN for the commit
// statuses (CHE-13303). The gate then reads the check runs alone, which
// checks: read covers, and returns a note that commit statuses were not read.
func (b *Broker) readyGate(ctx context.Context, g grant, nodeID string) (int, string, error) {
	var out struct {
		Data struct {
			Node struct {
				Mergeable string `json:"mergeable"`
				Commits   struct {
					Nodes []struct {
						Commit struct {
							Rollup *struct {
								Contexts struct {
									PageInfo struct {
										HasNextPage bool   `json:"hasNextPage"`
										EndCursor   string `json:"endCursor"`
									} `json:"pageInfo"`
									Nodes []struct {
										Type       string `json:"__typename"`
										Name       string `json:"name"`
										Context    string `json:"context"`
										Conclusion string `json:"conclusion"`
										State      string `json:"state"`
										IsRequired bool   `json:"isRequired"`
									} `json:"nodes"`
								} `json:"contexts"`
							} `json:"statusCheckRollup"`
						} `json:"commit"`
					} `json:"nodes"`
				} `json:"commits"`
			} `json:"node"`
		} `json:"data"`
		Errors []readyGraphQLError `json:"errors"`
	}
	var failed []string
	after := ""
	for page := 0; ; page++ {
		if page == readyMaxPages {
			return http.StatusBadGateway, "", notApplied{errors.New("github: the PR has too many check results to inspect; retry or mark it ready on GitHub")}
		}
		vars := map[string]string{"id": nodeID}
		if after != "" {
			vars["after"] = after
		}
		out.Data.Node.Commits.Nodes = nil
		status, err := b.gh(ctx, g, http.MethodPost, "/graphql", map[string]any{"query": readyQuery, "variables": vars}, &out)
		if err != nil {
			return status, "", err
		}
		if len(out.Errors) > 0 && forbiddenOnly(out.Errors) {
			return b.readyGateChecksOnly(ctx, g, nodeID)
		}
		if len(out.Errors) > 0 || out.Data.Node.Mergeable == "" {
			return http.StatusBadGateway, "", notApplied{errors.New("github: the PR's merge and check state could not be read; retry")}
		}
		if out.Data.Node.Mergeable == "CONFLICTING" {
			return http.StatusConflict, "", notApplied{refuse(codeNotReady, "the PR has merge conflicts (CONFLICTING); rebase or merge the base branch, push, then mark it ready")}
		}
		more := false
		for _, c := range out.Data.Node.Commits.Nodes {
			if c.Commit.Rollup == nil {
				continue
			}
			for _, n := range c.Commit.Rollup.Contexts.Nodes {
				if !n.IsRequired {
					continue
				}
				switch {
				case n.Type == "CheckRun" && failedConclusion[n.Conclusion]:
					failed = append(failed, n.Name)
				case n.Type == "StatusContext" && (n.State == "FAILURE" || n.State == "ERROR"):
					failed = append(failed, n.Context)
				}
			}
			if pi := c.Commit.Rollup.Contexts.PageInfo; pi.HasNextPage {
				if pi.EndCursor == "" || pi.EndCursor == after {
					return http.StatusBadGateway, "", notApplied{errors.New("github: the PR's check results could not be paged; retry")}
				}
				after, more = pi.EndCursor, true
			}
		}
		if !more {
			break
		}
	}
	if len(failed) > 0 {
		return http.StatusConflict, "", notApplied{refuse(codeNotReady, "required checks already failed: %s; fix them, push, then mark the PR ready", strings.Join(failed, ", "))}
	}
	return 0, "", nil
}

// readyGraphQLError is one entry of a GraphQL answer's errors.
type readyGraphQLError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Path    []any  `json:"path"`
}

// forbiddenOnly reports whether every error is GitHub refusing the token a
// permission it lacks on the commit status rollup (its path runs through
// statusCheckRollup, so the rollup itself or a context below it), the one
// failure the ready gate reads around. A refusal anywhere else is not a status
// denial and keeps the gate closed.
func forbiddenOnly(errs []readyGraphQLError) bool {
	for _, e := range errs {
		if e.Type != "FORBIDDEN" && !strings.Contains(e.Message, "Resource not accessible by integration") {
			return false
		}
		if !slices.Contains(e.Path, any("statusCheckRollup")) {
			return false
		}
	}
	return len(errs) > 0
}

// readyChecksNote is what a ready answer says when only check runs were read.
const readyChecksNote = "commit statuses were not read (the token lacks statuses: read); only check runs and the merge state were verified"

// readyChecksQuery reads the merge state and the latest commit's check runs
// without the status rollup, which needs statuses: read.
const readyChecksQuery = `query($id: ID!) { node(id: $id) { ... on PullRequest { mergeable commits(last: 1) { nodes { commit { checkSuites(first: 100) { pageInfo { hasNextPage } nodes { checkRuns(first: 100) { pageInfo { hasNextPage } nodes {
  name conclusion isRequired(pullRequestId: $id)
} } } } } } } } } }`

// readyGateChecksOnly is the ready gate's fallback when commit statuses are
// forbidden. It applies the same rules to the check runs alone and fails closed
// when it cannot see them all in one page.
func (b *Broker) readyGateChecksOnly(ctx context.Context, g grant, nodeID string) (int, string, error) {
	var out struct {
		Data struct {
			Node struct {
				Mergeable string `json:"mergeable"`
				Commits   struct {
					Nodes []struct {
						Commit struct {
							CheckSuites struct {
								PageInfo struct {
									HasNextPage bool `json:"hasNextPage"`
								} `json:"pageInfo"`
								Nodes []struct {
									CheckRuns struct {
										PageInfo struct {
											HasNextPage bool `json:"hasNextPage"`
										} `json:"pageInfo"`
										Nodes []struct {
											Name       string `json:"name"`
											Conclusion string `json:"conclusion"`
											IsRequired bool   `json:"isRequired"`
										} `json:"nodes"`
									} `json:"checkRuns"`
								} `json:"nodes"`
							} `json:"checkSuites"`
						} `json:"commit"`
					} `json:"nodes"`
				} `json:"commits"`
			} `json:"node"`
		} `json:"data"`
		Errors []readyGraphQLError `json:"errors"`
	}
	status, err := b.gh(ctx, g, http.MethodPost, "/graphql", map[string]any{"query": readyChecksQuery, "variables": map[string]string{"id": nodeID}}, &out)
	if err != nil {
		return status, "", err
	}
	if len(out.Errors) > 0 || out.Data.Node.Mergeable == "" {
		return http.StatusBadGateway, "", notApplied{errors.New("github: the PR's merge and check state could not be read; retry")}
	}
	if out.Data.Node.Mergeable == "CONFLICTING" {
		return http.StatusConflict, "", notApplied{refuse(codeNotReady, "the PR has merge conflicts (CONFLICTING); rebase or merge the base branch, push, then mark it ready")}
	}
	// With commit statuses unread, only a confirmed MERGEABLE answer is enough.
	if out.Data.Node.Mergeable != "MERGEABLE" {
		return http.StatusBadGateway, "", notApplied{errors.New("github: the PR's mergeability is not computed yet; retry")}
	}
	var failed []string
	for _, c := range out.Data.Node.Commits.Nodes {
		if c.Commit.CheckSuites.PageInfo.HasNextPage {
			return http.StatusBadGateway, "", notApplied{errors.New("github: the PR has too many check results to inspect; retry or mark it ready on GitHub")}
		}
		for _, suite := range c.Commit.CheckSuites.Nodes {
			if suite.CheckRuns.PageInfo.HasNextPage {
				return http.StatusBadGateway, "", notApplied{errors.New("github: the PR has too many check results to inspect; retry or mark it ready on GitHub")}
			}
			for _, n := range suite.CheckRuns.Nodes {
				if n.IsRequired && failedConclusion[n.Conclusion] {
					failed = append(failed, n.Name)
				}
			}
		}
	}
	if len(failed) > 0 {
		return http.StatusConflict, "", notApplied{refuse(codeNotReady, "required checks already failed: %s; fix them, push, then mark the PR ready", strings.Join(failed, ", "))}
	}
	return 0, readyChecksNote, nil
}

// failedConclusion lists check-run conclusions that are a finished failure.
var failedConclusion = map[string]bool{"FAILURE": true, "TIMED_OUT": true, "STARTUP_FAILURE": true}

// closableBy reports whether the run may act on pr with op. The PR must be in
// the pinned repository. A PR on the run's own task branch is always the run's
// own. Otherwise the PR must be on a task branch of the same issue, whichever
// agent or run made it: edit and comment take an open, unmerged PR; ready and
// close take an open, unmerged draft; draft takes an open, unmerged PR that is
// ready for review. Merge is a separate broker operation (mergeOp); review is none.
func closableBy(pin Pin, op string, pr ghPR) bool {
	if id, _ := pin.repoID(); pr.Head.Repo.ID != id {
		return false
	}
	branch := strings.TrimPrefix(pin.Ref, "refs/heads/")
	open := pr.State == "open" && !pr.Merged
	if pr.Head.Ref == branch {
		switch op {
		case "close":
			return pr.Draft && open
		case "draft":
			return open
		}
		return true
	}
	if !sameIssueBranch(branch, pr.Head.Ref) || !open {
		return false
	}
	if op == "draft" {
		return !pr.Draft
	}
	return pr.Draft || (op != "close" && op != "ready")
}

// issueOfBranch returns the issue part of a task branch. Task branches are
// agent/<agent>/<issue>-<task key>; the task key holds no "-", so everything
// between the agent and the last "-" names the issue.
func issueOfBranch(branch string) (issue string, ok bool) {
	rest, ok := strings.CutPrefix(branch, "agent/")
	if !ok {
		return "", false
	}
	agent, task, ok := strings.Cut(rest, "/")
	if !ok || agent == "" || strings.Contains(task, "/") {
		return "", false
	}
	dash := strings.LastIndex(task, "-")
	if dash <= 0 || dash == len(task)-1 {
		return "", false
	}
	return task[:dash], true
}

// sameIssueBranch reports whether other is a task branch of the same issue as
// branch, made by any agent.
func sameIssueBranch(branch, other string) bool {
	issue, ok := issueOfBranch(branch)
	if !ok {
		return false
	}
	o, ok := issueOfBranch(other)
	return ok && o == issue
}

// tagged adds the merge-method tag the gh guard shim adds, which a PR made
// through the broker would otherwise lack and fail the PR guard rules. The tag
// follows the task branch name; a title that already carries one is kept.
func tagged(title, ref string) string {
	if guard.HasTag(title) {
		return title
	}
	return title + " " + guard.TagForBranch(strings.TrimPrefix(ref, "refs/heads/"))
}

// readyOutcome reads a GraphQL answer to the ready or draft mutation (named by mutation). GraphQL answers 200
// for every outcome, so only two are definite: the success payload with no
// error, and an error with no data entry at all, which GraphQL raises before it
// executes anything. An error next to a data entry, or no payload, may have
// followed a mutation that ran.
func readyOutcome(mutation string, data json.RawMessage, hasErrors bool) error {
	var d map[string]*struct {
		PullRequest *struct{ ID string } `json:"pullRequest"`
	}
	_ = json.Unmarshal(data, &d)
	mark := d[mutation]
	switch {
	case !hasErrors && mark != nil && mark.PullRequest != nil && mark.PullRequest.ID != "":
		return nil
	case hasErrors && len(data) == 0:
		return notApplied{errors.New("github: graphql request failed before execution")}
	}
	return fmt.Errorf("github: graphql answer does not show whether the PR was updated (%s)", mutation)
}

// gh makes one authorized call and returns the HTTP status to answer with if
// it failed. GitHub's own error message is passed on; it never holds a token.
func (b *Broker) gh(ctx context.Context, g grant, method, path string, in, out any) (int, error) {
	status, _, err := b.ghHeader(ctx, g, method, path, in, out)
	return status, err
}

// ghHeader is gh that also returns the response headers once GitHub answered,
// so a caller that spends the shared API budget can settle it with them. The
// header is nil when no answer arrived.
func (b *Broker) ghHeader(ctx context.Context, g grant, method, path string, in, out any) (int, http.Header, error) {
	resp, err := b.tokens.call(ctx, method, path, g.token, in)
	if err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("github %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var msg struct{ Message string }
		_ = json.Unmarshal(body, &msg)
		if rl, ok := ParseRateLimit(resp.StatusCode, resp.Header, body, time.Now()); ok {
			return http.StatusTooManyRequests, resp.Header, notApplied{rl}
		}
		err := fmt.Errorf("github %s %s: status %d: %.200s", method, path, resp.StatusCode, msg.Message)
		if resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusRequestTimeout { // GitHub refused it
			err = notApplied{err}
		}
		return http.StatusBadGateway, resp.Header, err
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return http.StatusBadGateway, resp.Header, fmt.Errorf("github %s %s: malformed response", method, path)
		}
	}
	return 0, resp.Header, nil
}
