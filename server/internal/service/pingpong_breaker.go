package service

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/runguard"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The ping-pong breaker (CHE-12599): an issue that went in_progress -> blocked
// twice in 24 hours with no progress in between is bouncing between its author
// and the blocked step's handler. The next derived run of the blocked handler
// is refused and the issue is stamped stalled. It sits at the same queue door
// as the loop breaker; a person naming an agent never reaches it.

// ErrPingPong is returned when the breaker refuses a run. It wraps
// ErrRunBudgetExhausted so every enqueue caller already treats it as a refusal.
var ErrPingPong = fmt.Errorf("ping-pong breaker: the issue was blocked twice in 24 hours without progress: %w", ErrRunBudgetExhausted)

// PingPongTripped describes one refusal. Warn marks a would-be refusal when
// run_guards.pingpong is "warn".
type PingPongTripped struct {
	IssueID pgtype.UUID
	AgentID pgtype.UUID
	Cycles  int
	Warn    bool
}

var onPingPongTripped atomic.Pointer[func(context.Context, PingPongTripped)]

// SetOnPingPongTripped registers the function that stamps the issue (nil
// clears it). The service does not write labels or metadata.
func SetOnPingPongTripped(fn func(context.Context, PingPongTripped)) {
	if fn == nil {
		onPingPongTripped.Store(nil)
		return
	}
	onPingPongTripped.Store(&fn)
}

// pingPongForwardStatuses are the statuses whose entry counts as progress.
var pingPongForwardStatuses = []string{"in_review", "agent_review", "approved", "merged", "agent_accepted", "done"}

// guardPingPong refuses the run of a blocked issue's handler when the issue
// already bounced twice. Every other run passes untouched.
func guardPingPong(ctx context.Context, q *db.Queries, issueID pgtype.UUID, target RunTarget) error {
	issue, err := q.GetIssue(ctx, issueID)
	if err != nil || issue.Status != "blocked" {
		return nil // a missing issue fails on its own terms; only blocked runs are judged
	}
	ws, err := q.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return nil
	}
	mode := runguard.PingPongModeFromSettings(ws.Settings)
	if mode == runguard.Off {
		return nil
	}
	now := time.Now()
	transitions, progress, err := loadPingPongHistory(ctx, q, issueID, now.Add(-runguard.PingPongWindow))
	if err != nil {
		return fmt.Errorf("ping-pong breaker: %w", err)
	}
	if !runguard.PingPongTripped(transitions, progress, now) {
		return nil
	}
	event := PingPongTripped{IssueID: issueID, AgentID: target.AgentID, Cycles: runguard.PingPongCycles(transitions, progress, now), Warn: mode == runguard.Warn}
	if event.Warn {
		slog.Warn("ping-pong breaker would refuse", "issue_id", issueID, "cycles", event.Cycles)
		return nil
	}
	if hook := onPingPongTripped.Load(); hook != nil {
		// The guard runs inside the enqueue transaction; the hook writes on its own connection.
		goRunBudgetHook(func() { (*hook)(context.WithoutCancel(ctx), event) })
	}
	return ErrPingPong
}

// loadPingPongHistory reads the issue's status moves and progress markers
// since the window start: forward status moves, PRs linked and PR head changes.
func loadPingPongHistory(ctx context.Context, q *db.Queries, issueID pgtype.UUID, since time.Time) ([]runguard.Transition, []time.Time, error) {
	rows, err := q.Conn().Query(ctx, `
		SELECT created_at, COALESCE(details->>'from', ''), COALESCE(details->>'to', '')
		FROM activity_log
		WHERE issue_id = $1 AND action = 'status_changed' AND created_at > $2
		ORDER BY created_at`, issueID, since)
	if err != nil {
		return nil, nil, err
	}
	var transitions []runguard.Transition
	var progress []time.Time
	for rows.Next() {
		var t runguard.Transition
		if err := rows.Scan(&t.At, &t.From, &t.To); err != nil {
			rows.Close()
			return nil, nil, err
		}
		transitions = append(transitions, t)
		for _, forward := range pingPongForwardStatuses {
			if t.To == forward {
				progress = append(progress, t.At)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// Progress from a PR: a newly linked PR, and each head change. Head changes
	// are the PR event store's immutable head_changed rows, not check-suite
	// timestamps: a head without a suite still counts, and a later update to an
	// old head's suite does not.
	prRows, err := q.Conn().Query(ctx, `
		SELECT ip.linked_at FROM issue_pull_request ip WHERE ip.issue_id = $1 AND ip.linked_at > $2
		UNION ALL
		SELECT e.observed_at FROM issue_pr_event e
		WHERE e.issue_id = $1 AND e.kind = 'head_changed' AND e.observed_at > $2`, issueID, since)
	if err != nil {
		return nil, nil, err
	}
	defer prRows.Close()
	for prRows.Next() {
		var at time.Time
		if err := prRows.Scan(&at); err != nil {
			return nil, nil, err
		}
		progress = append(progress, at)
	}
	return transitions, progress, prRows.Err()
}
