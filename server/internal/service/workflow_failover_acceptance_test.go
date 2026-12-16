package service

// CHE-11540 (plan r2 step 6, V10): canonical model-origin identity through the
// real breaker consumers. Each case trips a persisted breaker with the real
// failure recorder (three spaced provider_server_error failures), then reads the
// persisted state back through admission, agent readiness and LabOf.

import (
	"context"
	"fmt"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/workflowfailover"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestWorkflowFailoverV10IdentityParityAcrossTripAdmitReadinessAndLab(t *testing.T) {
	cases := []struct {
		model, runtimeProvider, wantProvider string
	}{
		{"gemini-4-carbon-high", "gemini", "google"},
		{"gemini-4-neon-high", "gemini", "google"},
		{"gemini-4-hydrogen-high", "gemini", "google"},
		{"GeMiNi-4-CaRbOn-HiGh", "gemini", "google"},
		{"claude-sonnet-5-5", "claude", "anthropic"},
		{"claude-haiku-5-5", "claude", "anthropic"},
		{"claude-fable-5-2[1m]", "claude", "anthropic"},
		// Antigravity is a multi-vendor transport: a Claude model served through
		// it is Anthropic, never Google.
		{"claude-sonnet-5-5", "antigravity", "anthropic"},
	}
	for _, tc := range cases {
		t.Run(tc.runtimeProvider+"/"+tc.model, func(t *testing.T) {
			pool := newResolveOriginatorPool(t)
			ctx := context.Background()
			q := db.New(pool)
			workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
			ws, agentUUID, issueUUID := util.MustParseUUID(workspaceID), util.MustParseUUID(agentID), util.MustParseUUID(issueID)
			if _, err := pool.Exec(ctx, `UPDATE agent SET model=$2 WHERE id=$1`, agentUUID, tc.model); err != nil {
				t.Fatal(err)
			}
			var runtimeID pgtype.UUID
			if err := pool.QueryRow(ctx, `UPDATE agent_runtime SET provider=$2 WHERE id=(SELECT runtime_id FROM agent WHERE id=$1) RETURNING id`, agentUUID, tc.runtimeProvider).Scan(&runtimeID); err != nil {
				t.Fatal(err)
			}

			// Identity agreement: the breaker key, the catalog resolver and LabOf name one origin.
			if got, ok := ResolveModelProvider(tc.model); !ok || got != tc.wantProvider {
				t.Fatalf("ResolveModelProvider = (%q,%v), want %q", got, ok, tc.wantProvider)
			}
			if got, ok := ResolveBreakerProvider(tc.model); !ok || got != tc.wantProvider {
				t.Fatalf("ResolveBreakerProvider = (%q,%v), want %q", got, ok, tc.wantProvider)
			}
			if got := LabOf(tc.model, tc.runtimeProvider); got != tc.wantProvider {
				t.Fatalf("LabOf = %q, want %q (transport %q is not the lab)", got, tc.wantProvider, tc.runtimeProvider)
			}

			// Healthy before the trip.
			if got, err := ProviderBreakerAdmit(ctx, q, ws, tc.wantProvider); err != nil || got != "normal" {
				t.Fatalf("admit before trip = (%q,%v), want normal", got, err)
			}

			// Trip through the real failure recorder, not a direct UPDATE.
			var last pgtype.UUID
			for i, ago := range []int{120, 90, 60} {
				if err := pool.QueryRow(ctx, `
					INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, attempt, max_attempts, failure_reason, completed_at)
					VALUES ($1, $2, $3, 'failed', 0, 1, 3, 'agent_error.provider_server_error', now() - make_interval(secs => $4::int)) RETURNING id`,
					agentUUID, runtimeID, issueUUID, ago).Scan(&last); err != nil {
					t.Fatalf("seed failure %d: %v", i, err)
				}
			}
			if err := recordProviderServerFailure(ctx, q, db.AgentTaskQueue{AgentID: agentUUID, ID: last}); err != nil {
				t.Fatal(err)
			}

			var state string
			if err := pool.QueryRow(ctx, `SELECT state FROM provider_breaker WHERE workspace_id=$1 AND provider=$2`, ws, tc.wantProvider).Scan(&state); err != nil {
				t.Fatalf("no persisted breaker for %s: %v", tc.wantProvider, err)
			}
			if state != "open" {
				t.Fatalf("persisted state = %q, want open", state)
			}
			var audit int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM provider_breaker_audit WHERE workspace_id=$1 AND provider=$2 AND event='open' AND new_state='open'`, ws, tc.wantProvider).Scan(&audit); err != nil || audit != 1 {
				t.Fatalf("open audit rows = %d (err %v), want 1", audit, err)
			}
			var other int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM provider_breaker WHERE workspace_id=$1 AND provider<>$2`, ws, tc.wantProvider).Scan(&other); err != nil || other != 0 {
				t.Fatalf("breaker rows for other vendors = %d (err %v), want 0 (no vendor inferred from transport)", other, err)
			}

			// Consumers read the same key.
			if got, err := ProviderBreakerAdmit(ctx, q, ws, tc.wantProvider); err != nil || got != "hold" {
				t.Fatalf("admit after trip = (%q,%v), want hold", got, err)
			}
			agent, err := q.GetAgent(ctx, agentUUID)
			if err != nil {
				t.Fatal(err)
			}
			verdict, err := AgentReadiness(ctx, RuntimeLookup{Queries: q}, agent)
			if err != nil {
				t.Fatal(err)
			}
			if verdict.Reason != dispatch.ReasonProviderBreaker {
				t.Fatalf("readiness reason = %q, want %q", verdict.Reason, dispatch.ReasonProviderBreaker)
			}

			// The real claim path: a queued task for this agent is not claimable
			// while the breaker holds, and the same task is claimed after reset.
			// The queued work sits on its own issue: the tripping failures above
			// belong to a different one and must not affect claim eligibility.
			// The trip is already asserted; drop its evidence rows so the agent's
			// failure streak cannot be what holds the claim.
			if _, err := pool.Exec(ctx, `DELETE FROM agent_task_queue WHERE issue_id=$1 AND status='failed'`, issueUUID); err != nil {
				t.Fatal(err)
			}
			var workIssue, queued pgtype.UUID
			if err := pool.QueryRow(ctx, `
				INSERT INTO issue (workspace_id, number, title, creator_type, creator_id, assignee_type, assignee_id, priority)
				VALUES ($1, (SELECT COALESCE(max(number), 0) + 1 FROM issue WHERE workspace_id = $1), 'v10 queued work', 'member', $2, 'agent', $3, 'medium') RETURNING id`, ws, util.MustParseUUID(userID), agentUUID).Scan(&workIssue); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, `
				INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, attempt, max_attempts)
				VALUES ($1, $2, $3, 'queued', 0, 1, 3) RETURNING id`, agentUUID, runtimeID, workIssue).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			svc := NewTaskService(q, pool, nil, events.New())
			if got, err := svc.ClaimTaskForRuntime(ctx, runtimeID); err != nil || got != nil {
				t.Fatalf("claim during the %s hold = (%v, %v), want nothing", tc.wantProvider, got, err)
			}
			var queuedStatus string
			if err := pool.QueryRow(ctx, `SELECT status FROM agent_task_queue WHERE id=$1`, queued).Scan(&queuedStatus); err != nil || queuedStatus != "queued" {
				t.Fatalf("held task status = %q (err %v), want queued", queuedStatus, err)
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, found, err := ResetProviderBreaker(ctx, db.New(tx), ws, tc.wantProvider, util.MustParseUUID(userID)); err != nil || !found {
				_ = tx.Rollback(ctx)
				t.Fatalf("reset = (found %v, err %v)", found, err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if got, err := ProviderBreakerAdmit(ctx, q, ws, tc.wantProvider); err != nil || got != "normal" {
				t.Fatalf("admit after reset = (%q,%v), want normal", got, err)
			}
			claimed, err := svc.ClaimTaskForRuntime(ctx, runtimeID)
			if err != nil || claimed == nil || claimed.ID != queued {
				t.Fatalf("claim after reset = (%v, %v), want the held task %s", claimed, err, util.UUIDToString(queued))
			}
		})
	}
}

// Malformed and unknown identities stay unknown: no breaker key, no hold, no
// newly blocked readiness (unknown means cannot evaluate), and no vendor
// inference from a multi-vendor runtime alone.
func TestWorkflowFailoverV10MalformedAndUnknownModelsStayUnknown(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5-5[1m][2m]", "claude-fable-5-2[1m][1m]", "unresolved-che-11540", ""} {
		t.Run(model, func(t *testing.T) {
			pool := newResolveOriginatorPool(t)
			ctx := context.Background()
			q := db.New(pool)
			workspaceID, _, agentID, issueID := seedAttributionFixture(t, pool)
			ws, agentUUID, issueUUID := util.MustParseUUID(workspaceID), util.MustParseUUID(agentID), util.MustParseUUID(issueID)
			if _, err := pool.Exec(ctx, `UPDATE agent SET model=$2 WHERE id=$1`, agentUUID, model); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE agent_runtime SET provider='antigravity' WHERE id=(SELECT runtime_id FROM agent WHERE id=$1)`, agentUUID); err != nil {
				t.Fatal(err)
			}
			if _, ok := ResolveModelProvider(model); ok {
				t.Fatalf("ResolveModelProvider(%q) resolved", model)
			}
			if _, ok := ResolveBreakerProvider(model); ok {
				t.Fatalf("ResolveBreakerProvider(%q) resolved", model)
			}
			if got := LabOf(model, "antigravity"); got != "" {
				t.Fatalf("LabOf(%q, antigravity) = %q, want unknown (no vendor inferred from the multi-vendor harness)", model, got)
			}
			var runtimeID pgtype.UUID
			if err := pool.QueryRow(ctx, `SELECT runtime_id FROM agent WHERE id=$1`, agentUUID).Scan(&runtimeID); err != nil {
				t.Fatal(err)
			}
			var last pgtype.UUID
			for _, ago := range []int{120, 90, 60} {
				if err := pool.QueryRow(ctx, `
					INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, attempt, max_attempts, failure_reason, completed_at)
					VALUES ($1, $2, $3, 'failed', 0, 1, 3, 'agent_error.provider_server_error', now() - make_interval(secs => $4::int)) RETURNING id`,
					agentUUID, runtimeID, issueUUID, ago).Scan(&last); err != nil {
					t.Fatal(err)
				}
			}
			if err := recordProviderServerFailure(ctx, q, db.AgentTaskQueue{AgentID: agentUUID, ID: last}); err != nil {
				t.Fatal(err)
			}
			var rows int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM provider_breaker WHERE workspace_id=$1`, ws).Scan(&rows); err != nil || rows != 0 {
				t.Fatalf("unknown identity tripped a breaker: rows=%d err=%v", rows, err)
			}
			agent, err := q.GetAgent(ctx, agentUUID)
			if err != nil {
				t.Fatal(err)
			}
			verdict, err := AgentReadiness(ctx, RuntimeLookup{Queries: q}, agent)
			if err != nil {
				t.Fatal(err)
			}
			if verdict.Reason == dispatch.ReasonProviderBreaker || verdict.Reason == dispatch.ReasonProviderHold {
				t.Fatalf("unknown model newly blocked: reason %q", verdict.Reason)
			}
		})
	}
}

// countingDBTX counts the statements a selection issues.
type countingDBTX struct {
	inner db.DBTX
	n     atomic.Int64
}

func (c *countingDBTX) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	c.n.Add(1)
	return c.inner.Exec(ctx, sql, args...)
}

func (c *countingDBTX) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	c.n.Add(1)
	return c.inner.Query(ctx, sql, args...)
}

func (c *countingDBTX) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	c.n.Add(1)
	return c.inner.QueryRow(ctx, sql, args...)
}

// Plan C3: selection latency and statement count at the 16-alternative limit.
// Worst case: the primary is held and the first 15 alternates are rejected, so
// the 16th is the one admitted. The 100 ms p95 bound is the plan's disable
// threshold; the measured numbers are logged for the evidence packet.
func TestWorkflowFailoverSelectorLatencyAndQueryCountAtSixteenCandidates(t *testing.T) {
	f := newFailoverFixture(t)
	ctx := context.Background()

	rtOpenAI := f.addRuntime(t, "rt-openai", "codex")
	rtGoogle := f.addRuntime(t, "rt-google", "antigravity")
	primary := f.addAgent(t, "primary-openai", rtOpenAI, "gpt-5.6-sol")
	var alts []workflowfailover.Alternative
	for i := 0; i < 15; i++ {
		id := f.addAgent(t, fmt.Sprintf("held-alt-%d", i), rtOpenAI, "gpt-5.6-sol") // held provider: rejected
		alts = append(alts, workflowfailover.Alternative{AgentID: util.UUIDToString(id), RuntimeID: util.UUIDToString(rtOpenAI)})
	}
	last := f.addAgent(t, "healthy-alt", rtGoogle, "gemini-4-neon-high")
	alts = append(alts, workflowfailover.Alternative{AgentID: util.UUIDToString(last), RuntimeID: util.UUIDToString(rtGoogle)})
	f.setFailover(t, true, map[string][]workflowfailover.Alternative{util.UUIDToString(primary): alts})
	f.setBreaker(t, "openai", "open", "5 minutes")

	counter := &countingDBTX{inner: f.pool}
	q := db.New(counter)
	const runs = 60
	elapsed := make([]time.Duration, 0, runs)
	var statements int64
	for i := 0; i < runs; i++ {
		before := counter.n.Load()
		start := time.Now()
		dec, err := SelectWorkflowFailover(ctx, q, f.baseInput(primary))
		took := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if !dec.Rerouted || dec.SelectedAgentID != last || len(dec.Candidates) != 16 {
			t.Fatalf("selection = rerouted %v selected %s candidates %d, want the 16th alternate", dec.Rerouted, util.UUIDToString(dec.SelectedAgentID), len(dec.Candidates))
		}
		statements = counter.n.Load() - before
		elapsed = append(elapsed, took)
	}
	sort.Slice(elapsed, func(i, j int) bool { return elapsed[i] < elapsed[j] })
	p50, p95 := elapsed[runs/2], elapsed[runs*95/100]
	t.Logf("selector at 16 candidates: p50=%s p95=%s max=%s statements/selection=%d runs=%d", p50, p95, elapsed[runs-1], statements, runs)
	if p95 > 100*time.Millisecond {
		t.Fatalf("selector p95 = %s, over the 100 ms plan threshold", p95)
	}
}
