package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

// CI rerun wiring (CHE-12698, slice C of CHE-12679). The broker's
// `multica git ci rerun` refuses until its pin carries a CIRerunConfig: a
// budget that spends the shared GitHub API quota and a durable receipt store.
// Both live on the server (the budget ledger and receipt tables are not
// reachable from the daemon), so the config is a thin client of these task
// endpoints:
//
//	POST /api/daemon/tasks/{id}/github-budget/reservations[/{rid}/(recheck|complete|release)]
//	POST /api/daemon/tasks/{id}/ci-rerun-receipts

// ciBudgetHeaders are the only response headers the ledger reads.
var ciBudgetHeaders = []string{"X-RateLimit-Remaining", "X-RateLimit-Reset"}

// BrokerCIRerun returns the CIRerunConfig for a task's pin, or nil when there
// is no client or task to call the server with. accountLogin is the owner of
// the pinned repository: the server picks the workspace's GitHub installation
// of that account, because the daemon does not know installation ids.
func (c *Client) BrokerCIRerun(taskID, accountLogin string) *broker.CIRerunConfig {
	if c == nil || taskID == "" {
		return nil
	}
	return &broker.CIRerunConfig{
		Budget:  &ciRerunBudget{client: c, taskID: taskID, account: accountLogin},
		Receipt: func(ctx context.Context, r broker.CIRerunReceipt) error { return c.writeCIRerunReceipt(ctx, taskID, r) },
	}
}

func (c *Client) ciBudgetPath(taskID, rest string) string {
	return fmt.Sprintf("/api/daemon/tasks/%s/github-budget/reservations%s", url.PathEscape(taskID), rest)
}

type ciRerunBudget struct {
	client  *Client
	taskID  string
	account string
}

// Reserve asks the server for cost requests of the shared budget. An error
// means the budget says not now (or the server could not say).
func (b *ciRerunBudget) Reserve(ctx context.Context, cost int) (broker.CIReservation, error) {
	var res struct {
		ReservationID string `json:"reservation_id"`
	}
	req := map[string]any{"account_login": b.account, "cost": cost}
	if err := b.client.postJSON(ctx, b.client.ciBudgetPath(b.taskID, ""), req, &res); err != nil {
		return nil, ciServerError("reserve the GitHub API budget", err)
	}
	if res.ReservationID == "" {
		return nil, errors.New("reserve the GitHub API budget: the server returned no reservation id")
	}
	return &ciRerunReservation{b: b, id: res.ReservationID}, nil
}

type ciRerunReservation struct {
	b  *ciRerunBudget
	id string
}

func (r *ciRerunReservation) call(ctx context.Context, verb string, body any) error {
	path := r.b.client.ciBudgetPath(r.b.taskID, "/"+url.PathEscape(r.id)+"/"+verb)
	if err := r.b.client.postJSON(ctx, path, body, nil); err != nil {
		return ciServerError(verb+" the GitHub API budget reservation", err)
	}
	return nil
}

func (r *ciRerunReservation) Recheck(ctx context.Context) error { return r.call(ctx, "recheck", nil) }
func (r *ciRerunReservation) Release(ctx context.Context) error { return r.call(ctx, "release", nil) }

// Complete settles the reservation with the last rate-limit headers GitHub
// answered, or with none when no usable response arrived.
func (r *ciRerunReservation) Complete(ctx context.Context, h http.Header) error {
	headers := map[string]string{}
	for _, k := range ciBudgetHeaders {
		if v := h.Get(k); v != "" {
			headers[k] = v
		}
	}
	return r.call(ctx, "complete", map[string]any{"headers": headers})
}

func (c *Client) writeCIRerunReceipt(ctx context.Context, taskID string, r broker.CIRerunReceipt) error {
	body := map[string]any{
		"phase": r.Phase, "repo": r.Repo, "pr": r.PR, "head_sha": r.HeadSHA,
		"run_id": r.RunID, "attempt": r.Attempt, "outcome": r.Outcome, "reason": r.Reason,
	}
	path := fmt.Sprintf("/api/daemon/tasks/%s/ci-rerun-receipts", url.PathEscape(taskID))
	if err := c.postJSON(ctx, path, body, nil); err != nil {
		return ciServerError("store the "+r.Phase+" rerun receipt", err)
	}
	return nil
}

// ciServerError names what failed and keeps the server's answer, which carries
// the refusal code (github_budget_deferred, receipt_already_claimed, ...).
func ciServerError(what string, err error) error {
	var reqErr *requestError
	if errors.As(err, &reqErr) {
		return fmt.Errorf("%s: server answered %d: %s", what, reqErr.StatusCode, reqErr.Body)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// ciRerunConfig is the CIRerunConfig of a task's pin on repoURL. The server
// token source is the only one whose budget and receipts the server can see: a
// run on a local key has no shared ledger to spend, so its pin stays inert.
func (d *Daemon) ciRerunConfig(taskID, repoURL string) *broker.CIRerunConfig {
	if d == nil || d.cfg.Broker == nil || d.cfg.Broker.TokenSource != "server" {
		return nil
	}
	return d.client.BrokerCIRerun(taskID, ciRerunOwner(repoURL))
}

// ciRerunOwner is the account that owns the repository of repoURL, or "".
func ciRerunOwner(repoURL string) string {
	u := strings.TrimSuffix(strings.TrimSpace(repoURL), ".git")
	switch {
	case strings.HasPrefix(u, "git@github.com:"):
		u = strings.TrimPrefix(u, "git@github.com:")
	case strings.Contains(u, "github.com/"):
		u = u[strings.Index(u, "github.com/")+len("github.com/"):]
	default:
		return ""
	}
	owner, _, ok := strings.Cut(u, "/")
	if !ok {
		return ""
	}
	return owner
}
