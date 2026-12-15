package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// MergeRequest merges one open PR. It is not an own-PR operation: the PR is
// the author's, and the run that merges it must not be the run that wrote it.
// MatchHead is required and is the whole head commit the caller reviewed, so a
// push after the review makes the merge fail instead of landing unseen code.
type MergeRequest struct {
	Number    int    `json:"number"`
	Repo      string `json:"repo,omitempty"`   // owner/repo; one of the run's allowed repositories
	MatchHead string `json:"match_head"`       // full 40-hex head SHA the caller reviewed
	Method    string `json:"method,omitempty"` // squash or merge; empty reads the PR title's [squash]/[merge] tag
}

// MergeResult names the PR that was merged, or queued when the base branch
// enforces a merge queue.
type MergeResult struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Method string `json:"method"`
	Queued bool   `json:"queued,omitempty"`
}

// PRAuthors is what the server records about who wrote a PR's head, read for
// the merging run's task: the merging run's own agent and the agents recorded
// as authors (the PR author and the work-step contributors).
type PRAuthors struct {
	MergerAgentID  string
	AuthorAgentIDs []string
}

// MergeGuards are the server-held facts a merge needs. Both are required: a
// broker without them refuses every merge, because a merge with no authorship
// source or no repository policy would rest on the branch name alone.
type MergeGuards struct {
	// Authors reads the recorded authors of the exact PR head for this run's
	// task. An error, or no recorded author, refuses the merge.
	Authors func(ctx context.Context, repo string, number int, head string) (PRAuthors, error)
	// RepoAllowed applies the workspace repository allowlist to owner/repo,
	// read from the server at call time. An error, including an unreachable
	// server, refuses the merge.
	RepoAllowed func(ctx context.Context, repo string) error
}

// SetMergeGuards installs the guards a merge checks. The daemon calls it once
// after the broker starts.
func (b *Broker) SetMergeGuards(g MergeGuards) {
	b.pinMu.Lock()
	b.guards = g
	b.pinMu.Unlock()
}

func (b *Broker) mergeGuards() MergeGuards {
	b.pinMu.RLock()
	defer b.pinMu.RUnlock()
	return b.guards
}

const codeMergeRefused = "merge_refused" // the PR is not in a state the broker may merge

var headSHARE = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// mergeQueueQuery asks whether the PR's base branch enforces a merge queue.
const mergeQueueQuery = `query($id: ID!) { node(id: $id) { ... on PullRequest { mergeQueue { id } } } }`

// enqueueMutation puts the PR in the merge queue only while its head is still oid.
const enqueueMutation = `mutation($id: ID!, $oid: GitObjectID!) { enqueuePullRequest(input: {pullRequestId: $id, expectedHeadOid: $oid}) { mergeQueueEntry { id } } }`

func (b *Broker) handleMerge(w http.ResponseWriter, r *http.Request) {
	if b.tokens == nil {
		http.Error(w, "this run has no GitHub access", http.StatusNotImplemented)
		return
	}
	var req MergeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	pin, _ := b.snapshotPin()
	began := time.Now()
	res, status, err := b.mergeOp(r.Context(), pin, req)
	b.log.Info("broker pr merge", "repo", req.Repo, "number", req.Number, "status", status, "queued", res.Queued, "elapsed", time.Since(began), "error", err)
	if err != nil {
		writeRefusal(w, err, status, pin.OnRateLimited)
		return
	}
	_ = json.NewEncoder(w).Encode(res)
}

// agentOfBranch returns the agent segment of a task branch agent/<agent>/<name>.
func agentOfBranch(branch string) (string, bool) {
	rest, ok := strings.CutPrefix(branch, "agent/")
	if !ok {
		return "", false
	}
	agent, name, ok := strings.Cut(rest, "/")
	if !ok || agent == "" || name == "" || strings.Contains(name, "/") {
		return "", false
	}
	return agent, true
}

// mergerAgent is the agent segment this run's branches carry: the launch
// authority's, else the pinned task branch's.
func (b *Broker) mergerAgent(pin Pin) string {
	if b.launch.AgentSegment != "" {
		return b.launch.AgentSegment
	}
	a, _ := agentOfBranch(strings.TrimPrefix(pin.Ref, "refs/heads/"))
	return a
}

func (b *Broker) mergeOp(parent context.Context, pin Pin, req MergeRequest) (res MergeResult, status int, err error) {
	bad := func(format string, a ...any) (MergeResult, int, error) {
		return res, http.StatusBadRequest, fmt.Errorf(format, a...)
	}
	switch {
	case req.Number <= 0:
		return bad("merge needs a PR number")
	case !headSHARE.MatchString(req.MatchHead):
		return bad("merge needs --match-head-commit with the full 40-character head SHA you reviewed")
	case req.Method != "" && req.Method != "squash" && req.Method != "merge":
		return bad("merge method %q is not supported: use squash or merge", req.Method)
	}
	if b.launch.Elevated {
		return res, http.StatusForbidden, errors.New("an elevated run does not merge through the broker")
	}
	if pin.Elevation != nil {
		return res, http.StatusForbidden, errors.New("an elevated run does not merge through the broker")
	}
	if pin.Repo == "" {
		return res, http.StatusForbidden, errUnpinned()
	}
	guards := b.mergeGuards()
	if guards.Authors == nil || guards.RepoAllowed == nil {
		return res, http.StatusForbidden, refuse(codeMergeRefused, "this run has no authorship or repository policy source, so it cannot merge")
	}
	pinnedID, _ := pin.repoID()
	// The repository must be one the run is allowed to act on, whether the
	// caller named it or the pin or the launch default supplies it.
	slug, repoID, status, err := resolveReadTarget(ReadTokenRequest{Repo: req.Repo}, b.launch, true, strings.ToLower(pin.Slug), pinnedID)
	if err != nil {
		return res, status, err
	}
	// The repository needs an owned checkout of its own: a run that works in
	// several repositories holds one pin each, and a merge in one is no
	// reason to touch another.
	mergePin, ok := b.pinForSlug(slug)
	if !ok {
		return res, http.StatusForbidden, refuse(codeWrongRepo, "this run has no owned checkout of %s; run `multica repo checkout` for it first", slug)
	}
	if err := guards.RepoAllowed(parent, slug); err != nil {
		return res, http.StatusForbidden, refuse(codeWrongRepo, "%s: %v", slug, err)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	g, status, err := b.mintFor(parent, repoID, map[string]string{"contents": "write", "pull_requests": "write"})
	if err != nil {
		return res, status, err
	}
	defer b.revoke(g)
	deadline := mergePin.deadline()
	ctx, cancel := context.WithTimeout(parent, deadline)
	defer cancel()

	api := "/repos/" + slug
	pulls := fmt.Sprintf("%s/pulls/%d", api, req.Number)
	var pr ghPR
	if status, err = b.gh(ctx, g, http.MethodGet, pulls, nil, &pr); err != nil {
		return res, status, err
	}
	res = MergeResult{Number: pr.Number, URL: pr.HTMLURL}
	refused := func(code int, format string, a ...any) (MergeResult, int, error) {
		return res, code, refuse(codeMergeRefused, format, a...)
	}
	switch {
	case pr.State != "open" || pr.Merged:
		return refused(http.StatusConflict, "PR #%d is not open (state %s, merged %v)", pr.Number, pr.State, pr.Merged)
	case pr.Draft:
		return refused(http.StatusConflict, "PR #%d is a draft; it must be marked ready for review first", pr.Number)
	case !strings.EqualFold(pr.Head.SHA, req.MatchHead):
		return refused(http.StatusConflict, "PR #%d head is %s, not the %s you reviewed; review the new head first", pr.Number, pr.Head.SHA, req.MatchHead)
	}
	// The server's record of who wrote this head decides; the branch name only
	// adds a second way to refuse. Unknown authorship refuses.
	authors, err := guards.Authors(ctx, slug, req.Number, strings.ToLower(req.MatchHead))
	switch {
	case err != nil:
		return res, http.StatusBadGateway, notApplied{fmt.Errorf("the PR's recorded authors could not be read: %w", err)}
	case authors.MergerAgentID == "":
		return refused(http.StatusForbidden, "the server does not say which agent this run is, so it cannot prove the PR was written by another agent")
	case len(authors.AuthorAgentIDs) == 0:
		return refused(http.StatusForbidden, "PR #%d has no recorded author agent for this head, so the broker cannot prove another agent wrote it", pr.Number)
	case slices.Contains(authors.AuthorAgentIDs, authors.MergerAgentID):
		return refused(http.StatusForbidden, "PR #%d was written or continued by this run's agent; another agent must merge it", pr.Number)
	}
	if a, ok := agentOfBranch(pr.Head.Ref); ok && a == b.mergerAgent(pin) {
		return refused(http.StatusForbidden, "PR #%d head branch %q is this run's agent's own branch; another agent must merge it", pr.Number, pr.Head.Ref)
	}
	method := req.Method
	if method == "" {
		switch {
		case strings.HasSuffix(pr.Title, " [squash]"):
			method = "squash"
		case strings.HasSuffix(pr.Title, " [merge]"):
			method = "merge"
		default:
			return res, http.StatusBadRequest, errors.New("the PR title has no [squash] or [merge] tag: pass --squash or --merge")
		}
	}
	res.Method = method

	queued, status, err := b.mergeQueueOn(ctx, g, pr.NodeID)
	if err != nil {
		return res, status, err
	}
	if queued {
		var out struct {
			Data struct {
				Enqueue *struct {
					Entry *struct{ ID string } `json:"mergeQueueEntry"`
				} `json:"enqueuePullRequest"`
			} `json:"data"`
			Errors []struct{ Message string } `json:"errors"`
		}
		status, err = b.gh(ctx, g, http.MethodPost, "/graphql", map[string]any{
			"query":     enqueueMutation,
			"variables": map[string]string{"id": pr.NodeID, "oid": strings.ToLower(req.MatchHead)},
		}, &out)
		if err != nil {
			return res, status, err
		}
		if len(out.Errors) > 0 || out.Data.Enqueue == nil || out.Data.Enqueue.Entry == nil || out.Data.Enqueue.Entry.ID == "" {
			msg := "GitHub did not queue the PR"
			if len(out.Errors) > 0 {
				msg += ": " + truncate(out.Errors[0].Message)
			}
			return res, http.StatusConflict, notApplied{refuse(codeMergeRefused, "%s", msg)}
		}
		res.Queued = true
		return res, http.StatusOK, nil
	}
	var merged struct {
		Merged bool `json:"merged"`
	}
	if status, err = b.gh(ctx, g, http.MethodPut, pulls+"/merge", map[string]any{"sha": strings.ToLower(req.MatchHead), "merge_method": method}, &merged); err != nil {
		return res, status, err
	}
	if !merged.Merged {
		return res, http.StatusBadGateway, errors.New("github: the merge answer does not show the PR merged")
	}
	return res, http.StatusOK, nil
}

// mergeQueueOn reports whether the PR's base branch enforces a merge queue. It
// fails closed: when GitHub's answer cannot be read, nothing is merged.
func (b *Broker) mergeQueueOn(ctx context.Context, g grant, nodeID string) (bool, int, error) {
	var out struct {
		Data struct {
			Node *struct {
				MergeQueue *struct{ ID string } `json:"mergeQueue"`
			} `json:"node"`
		} `json:"data"`
		Errors []struct{ Message string } `json:"errors"`
	}
	status, err := b.gh(ctx, g, http.MethodPost, "/graphql", map[string]any{
		"query": mergeQueueQuery, "variables": map[string]string{"id": nodeID},
	}, &out)
	if err != nil {
		return false, status, err
	}
	if len(out.Errors) > 0 || out.Data.Node == nil {
		return false, http.StatusBadGateway, notApplied{errors.New("github: the base branch's merge queue state could not be read; retry")}
	}
	return out.Data.Node.MergeQueue != nil && out.Data.Node.MergeQueue.ID != "", 0, nil
}
