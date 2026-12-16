package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Refusal codes of POST /ci-rerun. A refusal body starts with its code.
const (
	codeCIUnavailable   = "ci_rerun_unavailable"   // no budget ledger or receipt sink: fail closed
	codeCINoPR          = "ci_no_pr"               // no open PR on the task branch
	codeCIAmbiguous     = "ci_pr_ambiguous"        // more than one open PR on the task branch
	codeCINotOwned      = "ci_pr_not_owned"        // the PR is not the run's own or a same-issue PR
	codeCINoFailedRun   = "ci_no_failed_run"       // no completed, failed run on the PR head
	codeCIAlreadyReran  = "ci_already_reran"       // the failed run is already past attempt 1
	codeCIHeadMoved     = "ci_head_moved"          // the PR head changed since the lookup
	codeCIBudget        = "ci_budget_deferred"     // the shared GitHub API budget says not now
	codeCINoReceipt     = "ci_receipt_unavailable" // the durable receipt could not be written
	codeCIRerunRefused  = "ci_rerun_refused"       // GitHub refused the rerun
	codeCIOutcomeUnsure = "ci_rerun_unknown"       // the POST ended with no proof either way
)

// ciRerunPerms is the whole credential of one rerun: one repository, a one-shot
// token that may rerun a workflow run. Reading the PR needs pull_requests:read.
// Nothing else is writable.
var ciRerunPerms = map[string]string{"actions": "write", "pull_requests": "read", "metadata": "read"}

// ciMaxRuns bounds the runs one call may rerun.
const ciMaxRuns = 5

// ciReadCalls is the GET count of one call without --pr: the open PR list, the
// PR, the run list and the head recheck.
const ciReadCalls = 4

// CIRerunRequest names the PR to rerun. Zero means the open PR of the task
// branch. There is no run, repository or head field: the broker picks the
// failed runs of the PR head itself.
type CIRerunRequest struct {
	PR int `json:"pr,omitempty"`
}

// CIRerunRun is one workflow run whose failed jobs were rerun.
type CIRerunRun struct {
	RunID   int64  `json:"run_id"`
	Name    string `json:"name,omitempty"`
	Attempt int    `json:"attempt"` // the attempt the rerun starts
}

// CIRerunResult is what the broker did.
type CIRerunResult struct {
	PR      int          `json:"pr"`
	URL     string       `json:"url"`
	HeadSHA string       `json:"head_sha"`
	Runs    []CIRerunRun `json:"runs"`
	// ReceiptError is set when the rerun landed but its closing receipt could
	// not be written. The opening receipt exists.
	ReceiptError string `json:"receipt_error,omitempty"`
}

// CIRerunReceipt is the durable record of one run's rerun. "started" is written
// before the POST: no receipt, no rerun.
type CIRerunReceipt struct {
	Phase   string    `json:"phase"` // started, completed, refused, unknown
	Task    string    `json:"task"`
	Repo    string    `json:"repo"`
	PR      int       `json:"pr"`
	HeadSHA string    `json:"head_sha"`
	RunID   int64     `json:"run_id"`
	Attempt int       `json:"attempt"`           // the attempt the rerun starts
	Outcome string    `json:"outcome,omitempty"` // rerun, refused, unknown
	Reason  string    `json:"reason,omitempty"`
	Time    time.Time `json:"time"`
}

// CIBudget is the shared GitHub API budget (ghbudget). Reserve answers with an
// error when the budget says not now; the caller never spends past it.
type CIBudget interface {
	Reserve(ctx context.Context, cost int) (CIReservation, error)
}

// CIReservation is one reserved cost: Recheck before the write, then Complete
// with the last response headers once a request went out, or Release if none did.
type CIReservation interface {
	Recheck(ctx context.Context) error
	Complete(ctx context.Context, h http.Header) error
	Release(ctx context.Context) error
}

// CIRerunConfig is what a run needs for `multica git ci rerun`.
type CIRerunConfig struct {
	Budget CIBudget
	// Receipt stores a receipt durably; an error means it is not stored.
	Receipt func(context.Context, CIRerunReceipt) error
}

type ghRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Attempt    int    `json:"run_attempt"`
}

func (b *Broker) handleCIRerun(w http.ResponseWriter, r *http.Request) {
	if b.tokens == nil {
		http.Error(w, "this run has no GitHub access", http.StatusNotImplemented)
		return
	}
	pin, pinned := b.snapshotPin()
	if !pinned {
		http.Error(w, errUnpinned().Error(), http.StatusForbidden)
		return
	}
	var req CIRerunRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.PR < 0 {
		http.Error(w, "bad request: pr must be a PR number", http.StatusBadRequest)
		return
	}
	began := time.Now()
	res, status, err := b.ciRerun(r.Context(), pin, req)
	b.log.Info("broker ci rerun", "task", b.task, "repo", pin.Repo, "pr", res.PR, "runs", len(res.Runs), "status", status, "elapsed", time.Since(began), "error", err)
	if err != nil {
		writeRefusal(w, err, status, pin.OnRateLimited)
		return
	}
	_ = json.NewEncoder(w).Encode(res)
}

func (b *Broker) ciRerun(parent context.Context, pin Pin, req CIRerunRequest) (res CIRerunResult, status int, err error) {
	cfg := pin.CIRerun
	if cfg == nil || cfg.Budget == nil || cfg.Receipt == nil {
		return res, http.StatusServiceUnavailable, refuse(codeCIUnavailable, "this run has no CI rerun budget or receipt store; ask the workspace owner to enable it (do not hand the rerun to a person)")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.activate(pin)

	rsv, err := cfg.Budget.Reserve(parent, ciReadCalls+ciMaxRuns)
	if err != nil {
		return res, http.StatusTooManyRequests, refuse(codeCIBudget, "the shared GitHub API budget is spent for now: %v", err)
	}
	sent := false // a request reached GitHub, so the reservation is settled, not released
	var lastHdr http.Header
	defer func() {
		ctx := context.WithoutCancel(parent)
		if sent {
			_ = rsv.Complete(ctx, lastHdr)
		} else {
			_ = rsv.Release(ctx)
		}
	}()

	g, status, err := b.mintWith(parent, ciRerunPerms)
	if err != nil {
		return res, status, err
	}
	defer b.revoke(g)
	ctx, cancel := context.WithTimeout(parent, pin.deadline())
	defer cancel()

	repo := "/repos/" + pin.Slug
	call := func(method, path string, in, out any) (int, error) {
		sent = true
		st, h, err := b.ghHeader(ctx, g, method, path, in, out)
		// The headers of the last request only: when it got no usable answer
		// they are nil, so Complete keeps the uncertain cost instead of
		// settling it with a quota count from before that request.
		lastHdr = h
		return st, err
	}

	pr, status, err := b.ciPR(call, pin, repo, req.PR)
	if err != nil {
		return res, status, err
	}
	res.PR, res.URL, res.HeadSHA = pr.Number, pr.HTMLURL, pr.Head.SHA

	var list struct {
		Runs []ghRun `json:"workflow_runs"`
	}
	q := url.Values{"head_sha": {pr.Head.SHA}, "per_page": {"100"}}
	if status, err = call(http.MethodGet, repo+"/actions/runs?"+q.Encode(), nil, &list); err != nil {
		return res, status, err
	}
	var todo []ghRun
	reran := false
	for _, run := range list.Runs {
		switch {
		case run.HeadSHA != pr.Head.SHA || run.Status != "completed" || run.Conclusion != "failure":
		case run.Attempt > 1:
			reran = true
		default:
			todo = append(todo, run)
		}
	}
	if len(todo) == 0 {
		if reran {
			return res, http.StatusConflict, refuse(codeCIAlreadyReran, "the failed run of PR #%d was already rerun once (run_attempt > 1); a second rerun is not automatic", pr.Number)
		}
		return res, http.StatusConflict, refuse(codeCINoFailedRun, "PR #%d head %.12s has no completed failed workflow run to rerun (cancelled, timed-out, running and green runs are not reran)", pr.Number, pr.Head.SHA)
	}
	sort.Slice(todo, func(i, j int) bool { return todo[i].ID < todo[j].ID })
	if len(todo) > ciMaxRuns {
		todo = todo[:ciMaxRuns]
	}

	// Recheck: the head the failed runs belong to must still be the PR head,
	// and the shared budget must still allow the write.
	var again ghPR
	if status, err = call(http.MethodGet, fmt.Sprintf("%s/pulls/%d", repo, pr.Number), nil, &again); err != nil {
		return res, status, err
	}
	if again.Head.SHA != pr.Head.SHA || again.State != "open" || again.Merged {
		return res, http.StatusConflict, refuse(codeCIHeadMoved, "PR #%d changed while the rerun was prepared (head %.12s is no longer its head); wait for CI on the new head", pr.Number, pr.Head.SHA)
	}
	if err := rsv.Recheck(ctx); err != nil {
		return res, http.StatusTooManyRequests, refuse(codeCIBudget, "the shared GitHub API budget changed before the write: %v", err)
	}

	for _, run := range todo {
		if status, err = b.ciRerunOne(ctx, pin, cfg, call, repo, pr, run, &res); err != nil {
			return res, status, err
		}
	}
	return res, http.StatusOK, nil
}

// ciPR resolves and checks the PR: the one named, or the open PR of the task
// branch. It must be open, in the pinned repository, on the task branch or a
// sibling task branch of the same issue.
func (b *Broker) ciPR(call func(method, path string, in, out any) (int, error), pin Pin, repo string, number int) (ghPR, int, error) {
	var pr ghPR
	if number == 0 {
		owner, _, _ := strings.Cut(pin.Slug, "/")
		branch := strings.TrimPrefix(pin.Ref, "refs/heads/")
		q := url.Values{"state": {"open"}, "head": {owner + ":" + branch}}
		var prs []ghPR
		if status, err := call(http.MethodGet, repo+"/pulls?"+q.Encode(), nil, &prs); err != nil {
			return pr, status, err
		}
		switch len(prs) {
		case 0:
			return pr, http.StatusNotFound, refuse(codeCINoPR, "no open PR has this task branch as its head; open one, or pass --pr for a PR of the same issue")
		case 1:
			number = prs[0].Number
		default:
			return pr, http.StatusConflict, refuse(codeCIAmbiguous, "more than one open PR has this task branch as its head; pass --pr")
		}
	}
	if status, err := call(http.MethodGet, fmt.Sprintf("%s/pulls/%d", repo, number), nil, &pr); err != nil {
		return pr, status, err
	}
	branch := strings.TrimPrefix(pin.Ref, "refs/heads/")
	id, _ := pin.repoID()
	if pr.Head.Repo.ID != id || pr.State != "open" || pr.Merged || !(pr.Head.Ref == branch || sameIssueBranch(branch, pr.Head.Ref)) {
		return pr, http.StatusForbidden, refuse(codeCINotOwned, "PR #%d is not an open PR of this run's repository on this task's branch or a branch of the same issue", number)
	}
	return pr, 0, nil
}

// ciRerunOne reruns the failed jobs of one run. The order is: authorize (an
// elevated run), write the "started" receipt, then the one POST. A receipt that
// cannot be stored stops the rerun before it is sent.
func (b *Broker) ciRerunOne(ctx context.Context, pin Pin, cfg *CIRerunConfig, call func(method, path string, in, out any) (int, error), repo string, pr ghPR, run ghRun, res *CIRerunResult) (status int, err error) {
	op, status, err := b.authorize(ctx, inputHash("ci-rerun", pin.Repo, pin.Ref, fmt.Sprint(pr.Number), pr.Head.SHA, fmt.Sprint(run.ID)))
	if err != nil {
		return status, err
	}
	defer func() { b.finish(op, err) }()
	rc := CIRerunReceipt{Task: pin.Task, Repo: pin.Slug, PR: pr.Number, HeadSHA: pr.Head.SHA, RunID: run.ID, Attempt: run.Attempt + 1}
	save := func(phase, outcome, reason string) error {
		rc.Phase, rc.Outcome, rc.Reason, rc.Time = phase, outcome, reason, time.Now().UTC()
		return cfg.Receipt(context.WithoutCancel(ctx), rc)
	}
	if rerr := save("started", "", ""); rerr != nil {
		b.log.Error("broker ci rerun receipt", "task", pin.Task, "run", run.ID, "error", rerr)
		return http.StatusServiceUnavailable, refuse(codeCINoReceipt, "the rerun receipt could not be stored, so nothing was sent: %v", rerr)
	}
	if werr := b.write(op); werr != nil {
		_ = save("refused", "refused", werr.Error())
		return http.StatusForbidden, werr
	}
	status, err = call(http.MethodPost, fmt.Sprintf("%s/actions/runs/%d/rerun-failed-jobs", repo, run.ID), nil, nil)
	if err != nil {
		reason := b.scrub(err.Error())
		if _, limited := asRateLimited(err); limited {
			_ = save("refused", "refused", reason)
			return status, err
		}
		if errors.As(err, new(notApplied)) {
			_ = save("refused", "refused", reason)
			return http.StatusBadGateway, notApplied{refuse(codeCIRerunRefused, "GitHub refused the rerun of run %d: %s", run.ID, reason)}
		}
		_ = save("unknown", "unknown", reason)
		return http.StatusBadGateway, refuse(codeCIOutcomeUnsure, "the rerun of run %d ended with no answer; read the run before retrying: %s", run.ID, reason)
	}
	res.Runs = append(res.Runs, CIRerunRun{RunID: run.ID, Name: run.Name, Attempt: rc.Attempt})
	if rerr := save("completed", "rerun", ""); rerr != nil {
		b.log.Error("broker ci rerun closing receipt", "task", pin.Task, "run", run.ID, "error", rerr)
		res.ReceiptError = rerr.Error()
	}
	return http.StatusOK, nil
}
