package service

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// shouldTrip runs the production rule with the production constants.
func shouldTrip(failures, successes []time.Time, now time.Time) bool {
	return providerBreakerShouldTrip(failures, successes, now, defaultProviderBreakerTripRule)
}

// spread returns n timestamps every step apart, the last one at now.
func spread(now time.Time, n int, step time.Duration) []time.Time {
	out := make([]time.Time, n)
	for i := range out {
		out[i] = now.Add(-time.Duration(n-1-i) * step)
	}
	return out
}

func TestProviderBreakerTripThresholdAndWindow(t *testing.T) {
	now := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	failures := []time.Time{now.Add(-4 * time.Minute), now.Add(-2 * time.Minute), now.Add(-time.Minute)}

	if shouldTrip(failures[:2], nil, now) {
		t.Fatal("N-1 failures must not trip the breaker")
	}
	if !shouldTrip(failures, nil, now) {
		t.Fatal("N failures within the window must trip the breaker")
	}
	if shouldTrip([]time.Time{now.Add(-6 * time.Minute), now.Add(-time.Minute), now}, nil, now) {
		t.Fatal("a failure outside the window must not count")
	}
	if !shouldTrip([]time.Time{now.Add(-time.Minute), now.Add(-30 * time.Second), now.Add(time.Second)}, nil, now) {
		t.Fatal("database timestamps slightly ahead of the application clock must count")
	}
	if shouldTrip([]time.Time{now.Add(-3 * time.Second), now.Add(-2 * time.Second), now.Add(-time.Second)}, nil, now) {
		t.Fatal("failures within one burst must count as a single signal")
	}
	if !shouldTrip([]time.Time{now.Add(-100 * time.Second), now.Add(-99 * time.Second), now.Add(-50 * time.Second), now.Add(-time.Second)}, nil, now) {
		t.Fatal("a burst plus two later distinct failures must trip")
	}
}

// CHE-12420: a ~15s provider blip fails three concurrent tasks as their CLI
// retries land 5-15s apart. That is one signal, not three.
func TestProviderBreakerSingleTransientBlipDoesNotTrip(t *testing.T) {
	now := time.Date(2026, 12, 11, 8, 0, 15, 0, time.UTC)
	blip := []time.Time{now.Add(-15 * time.Second), now.Add(-9 * time.Second), now}
	if shouldTrip(blip, nil, now) {
		t.Fatal("one 15s blip across 3 concurrent tasks must not trip")
	}
	// Healthy traffic around the blip changes nothing.
	if shouldTrip(blip, spread(now.Add(-time.Second), 8, 6*time.Second), now) {
		t.Fatal("a blip amid healthy completions must not trip")
	}
}

// CHE-12420: replay of a sustained outage: 14 failures, 0 successes.
func TestProviderBreakerSustainedOutageReplayTrips(t *testing.T) {
	now := time.Date(2026, 12, 11, 8, 3, 0, 0, time.UTC) // 15:03 ICT
	failures := spread(now, 14, 13*time.Second)          // 14 failures over ~3 minutes
	if !shouldTrip(failures, nil, now) {
		t.Fatal("14/14 failures with no success must trip")
	}
	// The breaker trips promptly: one minute in, the third distinct signal.
	oneMinute := now.Add(-2 * time.Minute)
	if !shouldTrip(spread(oneMinute, 7, 10*time.Second), nil, oneMinute) {
		t.Fatal("the third distinct signal of a total outage must trip")
	}
	// A stale success from before the outage does not hide it.
	if !shouldTrip(failures, []time.Time{now.Add(-4*time.Minute - 30*time.Second)}, now) {
		t.Fatal("a success older than the failure run must not suppress a total-outage trip")
	}
}

// CHE-12420: three scattered 502s amid 30 healthy completions are a <10% error rate.
func TestProviderBreakerScatteredFailuresAmidSuccessesDoNotTrip(t *testing.T) {
	now := time.Date(2026, 12, 11, 8, 5, 0, 0, time.UTC)
	successes := spread(now.Add(-time.Second), 30, 9*time.Second) // ~4.5 minutes of traffic
	failures := []time.Time{now.Add(-200 * time.Second), now.Add(-100 * time.Second), now.Add(-5 * time.Second)}
	if shouldTrip(failures, successes, now) {
		t.Fatal("3 failures amid 30 successes in 5m must not trip")
	}
}

func TestProviderBreakerSustainedFailureRatioTrips(t *testing.T) {
	now := time.Date(2026, 12, 11, 8, 5, 0, 0, time.UTC)
	rule := defaultProviderBreakerTripRule
	// 5 failures + 5 successes in 60s: exactly 10 outcomes at exactly 50%.
	failures := spread(now, 5, 10*time.Second)
	successes := spread(now.Add(-5*time.Second), 5, 10*time.Second)
	if !providerBreakerShouldTrip(failures, successes, now, rule) {
		t.Fatal("50% failures across 10 outcomes in 60s must trip")
	}
	// One more success drops the ratio to 5/11, below 50%.
	if providerBreakerShouldTrip(failures, append(successes, now.Add(-time.Second)), now, rule) {
		t.Fatal("under 50% failures must not trip")
	}
	// 9 outcomes are too few to judge a ratio.
	if providerBreakerShouldTrip(failures[:4], successes, now, rule) {
		t.Fatal("fewer than 10 outcomes must not trip on ratio")
	}
	// Outcomes older than the ratio window do not count toward it.
	old := spread(now.Add(-2*time.Minute), 5, 10*time.Second)
	if providerBreakerShouldTrip(append(old, now), spread(now.Add(-2*time.Minute), 5, 10*time.Second), now, rule) {
		t.Fatal("outcomes outside the 60s ratio window must not trip")
	}
}

func TestProviderBreakerDisposition(t *testing.T) {
	for _, state := range []string{"open", "half_open"} {
		if got := providerBreakerDisposition(state, false); got != "hold" {
			t.Errorf("state %q before next_probe_at: disposition = %q, want hold", state, got)
		}
		if got := providerBreakerDisposition(state, true); got != "normal" {
			t.Errorf("state %q once due: disposition = %q, want normal", state, got)
		}
	}
	for _, due := range []bool{false, true} {
		if got := providerBreakerDisposition("draining", due); got != "hold" {
			t.Errorf("draining (due=%v): disposition = %q, want hold", due, got)
		}
	}
	for _, state := range []string{"closed", "unknown"} {
		if got := providerBreakerDisposition(state, false); got != "normal" {
			t.Errorf("state %q: disposition = %q, want normal", state, got)
		}
	}
}

func TestRecordProviderSuccessIgnoresNonCompletedTasks(t *testing.T) {
	for _, status := range []string{"failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			if err := recordProviderSuccess(context.Background(), nil, db.AgentTaskQueue{Status: status}); err != nil {
				t.Fatalf("recordProviderSuccess for %s task: %v", status, err)
			}
		})
	}
}

func TestCompleteTaskWritesProviderSuccessEvidenceOnlyForCompletedTasks(t *testing.T) {
	d := newDeliveryFixture(t)
	ctx := context.Background()
	pool := d.f.Pool
	agentID := util.MustParseUUID(d.agentID)
	if _, err := pool.Exec(ctx, `UPDATE agent SET model='gpt-5.6-sol' WHERE id=$1`, agentID); err != nil {
		t.Fatal(err)
	}
	var workspaceID pgtype.UUID
	if err := pool.QueryRow(ctx, `SELECT workspace_id FROM agent WHERE id=$1`, agentID).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	complete := func(task pgtype.UUID) {
		t.Helper()
		if !d.complete(t, task, "") {
			t.Fatal("completion did not transition the running task")
		}
	}
	complete(d.runningTask(t, nil))
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'`, workspaceID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("completion without breaker state created %d rows, want 1", count)
	}
	if _, err := pool.Exec(ctx, `UPDATE provider_breaker SET state='open', last_success_at=NULL, next_probe_at=now() + interval '5 minutes' WHERE workspace_id=$1 AND provider='openai'`, workspaceID); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"failed", "cancelled"} {
		task := d.runningTask(t, nil)
		if _, err := pool.Exec(ctx, `UPDATE agent_task_queue SET status=$1, completed_at=now() WHERE id=$2`, status, task); err != nil {
			t.Fatal(err)
		}
		if d.complete(t, task, "") {
			t.Fatalf("completion transitioned a %s task", status)
		}
		var lastSuccess pgtype.Timestamptz
		if err := pool.QueryRow(ctx, `SELECT last_success_at FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'`, workspaceID).Scan(&lastSuccess); err != nil {
			t.Fatal(err)
		}
		if lastSuccess.Valid {
			t.Fatalf("%s task wrote success evidence at %s", status, lastSuccess.Time)
		}
	}
	complete(d.runningTask(t, nil))
	var lastSuccess pgtype.Timestamptz
	if err := pool.QueryRow(ctx, `SELECT last_success_at FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'`, workspaceID).Scan(&lastSuccess); err != nil {
		t.Fatal(err)
	}
	if !lastSuccess.Valid {
		t.Fatal("successful completion did not record provider evidence")
	}
}

func TestProviderBreakerAdmitReadsPersistedState(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, _, _, _ := seedAttributionFixture(t, pool)
	parsedWorkspaceID := util.MustParseUUID(workspaceID)
	if _, err := pool.Exec(ctx, `INSERT INTO provider_breaker (workspace_id, provider, state, next_probe_at) VALUES ($1, 'openai', 'open', now() + interval '5 minutes')`, parsedWorkspaceID); err != nil {
		t.Fatal(err)
	}
	got, err := ProviderBreakerAdmit(ctx, db.New(pool), parsedWorkspaceID, "openai")
	if err != nil {
		t.Fatal(err)
	}
	if got != "hold" {
		t.Fatalf("persisted open breaker admission = %q, want hold", got)
	}
	got, err = ProviderBreakerAdmit(ctx, db.New(pool), parsedWorkspaceID, "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if got != "normal" {
		t.Fatalf("Claude provider admission under an OpenAI breaker = %q, want normal", got)
	}
}

func TestRecordProviderSuccessCreatesClosedRowAndPreservesHold(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, _, agentID, _ := seedAttributionFixture(t, pool)
	setWorkspaceProviderHold(t, pool, workspaceID, agentID, "gpt-5.6-sol", "")
	agentUUID := util.MustParseUUID(agentID)
	workspaceUUID := util.MustParseUUID(workspaceID)
	task := db.AgentTaskQueue{AgentID: agentUUID, Status: "completed"}
	q := db.New(pool)

	setWorkspaceProviderHold(t, pool, workspaceID, agentID, "gpt-5.6-sol", "openai")
	if err := recordProviderSuccess(ctx, q, task); err != nil {
		t.Fatal(err)
	}
	var state string
	var lastSuccess pgtype.Timestamptz
	if err := pool.QueryRow(ctx, `SELECT state, last_success_at FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'`, workspaceUUID).Scan(&state, &lastSuccess); err != nil {
		t.Fatal(err)
	}
	if state != "closed" || !lastSuccess.Valid {
		t.Fatalf("hold success evidence state=%q last_success_valid=%t, want closed/true", state, lastSuccess.Valid)
	}
	var holdPreserved bool
	if err := pool.QueryRow(ctx, `SELECT settings @> '{"provider_holds":[{"provider":"openai","text":"CHE-607 test hold"}]}'::jsonb FROM workspace WHERE id=$1`, workspaceUUID).Scan(&holdPreserved); err != nil {
		t.Fatal(err)
	}
	if !holdPreserved {
		t.Fatal("provider hold settings changed")
	}
	if _, err := pool.Exec(ctx, `UPDATE provider_breaker SET state='open' WHERE workspace_id=$1 AND provider='openai'`, workspaceUUID); err != nil {
		t.Fatal(err)
	}
	agent, err := q.GetAgent(ctx, agentUUID)
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := AgentReadiness(ctx, RuntimeLookup{Queries: q}, agent)
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Reason != dispatch.ReasonProviderHold {
		t.Fatalf("human hold precedence over open breaker = %q, want %q", verdict.Reason, dispatch.ReasonProviderHold)
	}
}

func TestOpenProviderBreakerUsesPersistedCoolOff(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, _, _, _ := seedAttributionFixture(t, pool)
	workspaceUUID := util.MustParseUUID(workspaceID)
	if _, err := pool.Exec(ctx, `INSERT INTO provider_breaker (workspace_id, provider, state, cool_off_s) VALUES ($1, 'openai', 'closed', 17)`, workspaceUUID); err != nil {
		t.Fatal(err)
	}
	changed, err := db.New(pool).OpenProviderBreaker(ctx, db.OpenProviderBreakerParams{
		WorkspaceID: workspaceUUID, Provider: "openai", TripEvidence: []pgtype.UUID{}, ExpectedVersion: 1, CoolOffSeconds: providerBreakerCoolOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("breaker rows changed = %d, want 1", changed)
	}
	var coolOff int
	if err := pool.QueryRow(ctx, `SELECT extract(epoch FROM next_probe_at - opened_at)::int FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'`, workspaceUUID).Scan(&coolOff); err != nil {
		t.Fatal(err)
	}
	if coolOff != 17 {
		t.Fatalf("next probe cool-off = %d seconds, want persisted 17", coolOff)
	}
}

func TestProviderBreakerTripsOnlyForSameProviderServerFailuresAndSerializesConcurrentTrips(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
	agentUUID := util.MustParseUUID(agentID)
	workspaceUUID := util.MustParseUUID(workspaceID)
	issueUUID := util.MustParseUUID(issueID)
	if _, err := pool.Exec(ctx, `UPDATE agent SET model='gpt-5.6-sol' WHERE id=$1`, agentUUID); err != nil {
		t.Fatal(err)
	}
	var runtimeID pgtype.UUID
	if err := pool.QueryRow(ctx, `SELECT runtime_id FROM agent WHERE id=$1`, agentUUID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	var claudeAgentID pgtype.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, name, runtime_mode, runtime_config, runtime_id, visibility,
			max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, model)
		SELECT workspace_id, 'breaker-claude', runtime_mode, runtime_config, runtime_id, visibility,
			max_concurrent_tasks, $2, instructions, custom_env, custom_args, 'claude-sonnet-5[1m]'
		FROM agent WHERE id=$1 RETURNING id`, agentUUID, util.MustParseUUID(userID)).Scan(&claudeAgentID); err != nil {
		t.Fatal(err)
	}
	failures := 0
	insertFailed := func(agent pgtype.UUID, reason string) pgtype.UUID {
		t.Helper()
		failures++ // spaced out: a same-instant burst counts as one signal
		var taskID pgtype.UUID
		if err := pool.QueryRow(ctx, `
			INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, attempt, max_attempts, failure_reason, completed_at)
			VALUES ($1, $2, $3, 'failed', 0, 1, 3, $4, now() - make_interval(secs => $5::int)) RETURNING id`, agent, runtimeID, issueUUID, reason, 30*(5-failures)).Scan(&taskID); err != nil {
			t.Fatal(err)
		}
		return taskID
	}
	first := insertFailed(agentUUID, "agent_error.provider_server_error")
	second := insertFailed(agentUUID, "agent_error.provider_server_error")
	insertFailed(agentUUID, "agent_error.rate_limited")
	insertFailed(claudeAgentID, "agent_error.provider_server_error")
	if err := recordProviderServerFailure(ctx, db.New(pool), db.AgentTaskQueue{AgentID: agentUUID}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM provider_breaker WHERE workspace_id=$1`, workspaceUUID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("non-matching failures tripped breaker; rows=%d, want 0", count)
	}
	third := insertFailed(agentUUID, "agent_error.provider_server_error")
	var wg sync.WaitGroup
	errCh := make(chan error, 3)
	for _, taskID := range []pgtype.UUID{first, second, third} {
		wg.Add(1)
		go func(taskID pgtype.UUID) {
			defer wg.Done()
			tx, err := pool.Begin(ctx)
			if err != nil {
				errCh <- err
				return
			}
			if err = recordProviderServerFailure(ctx, db.New(tx), db.AgentTaskQueue{AgentID: agentUUID, ID: taskID}); err == nil {
				err = tx.Commit(ctx)
			} else {
				_ = tx.Rollback(ctx)
			}
			errCh <- err
		}(taskID)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'`, workspaceUUID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("concurrent trip row count = %d, want 1", count)
	}
}

// CHE-4381: the refusal text for a provider breaker names the provider and the
// opened_at / next_probe_at times in ICT, and is not the CLI-reinstall text.
func TestRuntimeUnusableNoticeProviderBreaker(t *testing.T) {
	openedAt := time.Date(2026, 11, 7, 5, 0, 0, 0, time.UTC)
	detail := providerBreakerNotice("openai", openedAt, openedAt.Add(5*time.Minute))
	notice := RuntimeUnusableNotice("Mika", AgentVerdict{Reason: dispatch.ReasonProviderBreaker, Detail: detail})
	for _, want := range []string{"openai", "2026-11-07 12:00 ICT", "2026-11-07 12:05 ICT"} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice lacks %q:\n%s", want, notice)
		}
	}
	if strings.Contains(notice, "Reinstall") {
		t.Errorf("a breaker hold is not a CLI problem:\n%s", notice)
	}
}

// CHE-4408: an open breaker is a wait, not a refusal. The claim path already
// holds queued work until the probe is due, so assign/mention/comment triggers
// must queue instead of leaving a refused trigger with no retry.
func TestAgentReadinessProviderBreakerIsWaitable(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, _, agentID, _ := seedAttributionFixture(t, pool)
	ws, agent := util.MustParseUUID(workspaceID), util.MustParseUUID(agentID)
	if _, err := pool.Exec(ctx, `UPDATE agent SET model = 'gpt-5.6-terra' WHERE id = $1`, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO provider_breaker (workspace_id, provider, state, next_probe_at) VALUES ($1, 'openai', 'open', now() + interval '5 minutes')`, ws); err != nil {
		t.Fatal(err)
	}
	queries := db.New(pool)
	a, err := queries.GetAgent(ctx, agent)
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := AgentReadiness(ctx, RuntimeLookup{Queries: queries}, a)
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Blocked() || verdict.Ready() || verdict.Reason != dispatch.ReasonProviderBreaker {
		t.Fatalf("open breaker verdict = %+v, want waitable with reason provider_breaker", verdict)
	}

	// A broken runtime still wins: waiting on the breaker cannot fix it.
	if _, err := pool.Exec(ctx, `UPDATE agent SET runtime_id = NULL WHERE id = $1`, agent); err != nil {
		t.Fatal(err)
	}
	a, _ = queries.GetAgent(ctx, agent)
	verdict, err = AgentReadiness(ctx, RuntimeLookup{Queries: queries}, a)
	if err != nil {
		t.Fatal(err)
	}
	if !verdict.Blocked() || verdict.Reason != dispatch.ReasonAgentRuntimeRequired {
		t.Fatalf("unbound agent under an open breaker = %+v, want blocked agent_runtime_required", verdict)
	}
}

// CHE-4408: a squad assignment during a breaker hold must still reach the
// leader's queue. The trigger gate used to skip every non-ready leader, so the
// handoff was lost and nothing could retry it after the probe.
func TestWillEnqueueRunSquadLeaderQueuesDuringBreakerHold(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
	ws, agent := util.MustParseUUID(workspaceID), util.MustParseUUID(agentID)
	if _, err := pool.Exec(ctx, `UPDATE agent SET model = 'gpt-5.6-terra' WHERE id = $1`, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO provider_breaker (workspace_id, provider, state, next_probe_at) VALUES ($1, 'openai', 'open', now() + interval '5 minutes')`, ws); err != nil {
		t.Fatal(err)
	}
	var squadID string
	if err := pool.QueryRow(ctx, `INSERT INTO squad (workspace_id, name, leader_id, creator_id) VALUES ($1, 'che4408 squad', $2, $3) RETURNING id`,
		ws, agent, util.MustParseUUID(userID)).Scan(&squadID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE issue SET status = 'todo', assignee_type = 'squad', assignee_id = $2 WHERE id = $1`, util.MustParseUUID(issueID), util.MustParseUUID(squadID)); err != nil {
		t.Fatal(err)
	}
	queries := db.New(pool)
	issue, err := queries.GetIssue(ctx, util.MustParseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	svc := &IssueService{Queries: queries}
	trigger, ok := svc.WillEnqueueRun(ctx, IssueTriggerInput{Issue: issue, AssigneeChanged: true}, IssueTriggerProbe{})
	if !ok || trigger.AgentID != agent {
		t.Fatalf("squad leader under an open breaker = (%+v, %v), want a trigger for the leader", trigger, ok)
	}
}

func TestResolveBreakerProviderIsolatesCustomEndpoints(t *testing.T) {
	cases := []struct {
		model        string
		wantBreaker  string
		wantOK       bool
		wantPolicy   string
		wantPolicyOK bool
	}{
		{"gpt-6.1-sol", "openai", true, "openai", true},
		{"custom:edge-openai:gpt-6.1-sol", "custom:edge-openai", true, "openai", true},
		{"Custom:Edge-OpenAI:gpt-6.1-sol", "custom:edge-openai", true, "openai", true},
		{"custom:edge-anthropic:claude-sonnet-5", "custom:edge-anthropic", true, "anthropic", true},
		{"antigravity/gemini-4-carbon-high", "google", true, "google", true},
		{"custom:edge-openai:unknown-model-xyz", "", false, "", false},
		{"unknown-model-xyz", "", false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := ResolveBreakerProvider(tc.model)
			if got != tc.wantBreaker || ok != tc.wantOK {
				t.Errorf("ResolveBreakerProvider(%q) = (%q, %v), want (%q, %v)", tc.model, got, ok, tc.wantBreaker, tc.wantOK)
			}
			pol, pok := ResolveModelProvider(tc.model)
			if pol != tc.wantPolicy || pok != tc.wantPolicyOK {
				t.Errorf("ResolveModelProvider(%q) = (%q, %v), want (%q, %v)", tc.model, pol, pok, tc.wantPolicy, tc.wantPolicyOK)
			}
		})
	}
}

func TestProviderBreakerCustomEndpointIsolation(t *testing.T) {
	r := newBreakerRig(t)
	ctx := context.Background()
	q := db.New(r.pool)
	svc := NewTaskService(q, r.pool, nil, events.New())

	var customAgentID pgtype.UUID
	if err := r.pool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, name, runtime_mode, runtime_config, runtime_id, visibility,
			max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, model)
		SELECT workspace_id, 'custom-edge-agent', runtime_mode, runtime_config, runtime_id, visibility,
			max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, 'custom:edge-openai:gpt-6.1-sol'
		FROM agent WHERE id=$1 RETURNING id`, r.agentID).Scan(&customAgentID); err != nil {
		t.Fatal(err)
	}
	var customIssueID pgtype.UUID
	if err := r.pool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, number, title, creator_type, creator_id, assignee_type, assignee_id, priority)
		SELECT workspace_id, (SELECT COALESCE(max(number), 0) + 1 FROM issue WHERE workspace_id = i.workspace_id), 'custom endpoint issue', creator_type, creator_id, 'agent', $2, priority
		FROM issue i WHERE id=$1 RETURNING id`, r.issue, customAgentID).Scan(&customIssueID); err != nil {
		t.Fatal(err)
	}

	// Open the workspace-wide openai breaker (tripped by the default endpoint).
	r.breaker(t, "open", time.Hour, 300, pgtype.UUID{})

	// Enqueue for custom:edge-openai:gpt-6.1-sol: must stay queued, not held by openai breaker.
	customIssue, err := q.GetIssue(ctx, customIssueID)
	if err != nil {
		t.Fatal(err)
	}
	customTask, err := svc.EnqueueTaskForIssue(ctx, customIssue)
	if err != nil {
		t.Fatal(err)
	}
	if customTask.Status != "queued" || strings.Contains(string(customTask.Context), "provider_hold") {
		t.Fatalf("custom endpoint task = status:%s context:%s; want queued without provider_hold", customTask.Status, customTask.Context)
	}
	claimed, err := svc.ClaimTask(ctx, customAgentID)
	if err != nil || claimed == nil || claimed.ID != customTask.ID {
		t.Fatalf("custom endpoint claim under openai breaker = %v, %v; want %s claimed", claimed, err, util.UUIDToString(customTask.ID))
	}

	// Meanwhile, standard openai agent is still held by the open openai breaker.
	defaultIssue, err := q.GetIssue(ctx, r.issue)
	if err != nil {
		t.Fatal(err)
	}
	defaultTask, err := svc.EnqueueTaskForIssue(ctx, defaultIssue)
	if err != nil {
		t.Fatal(err)
	}
	var defaultCtx struct {
		ProviderHold *struct {
			Provider string `json:"provider"`
		} `json:"provider_hold"`
	}
	if err := json.Unmarshal(defaultTask.Context, &defaultCtx); err != nil {
		t.Fatal(err)
	}
	if defaultTask.Status != "deferred" || defaultCtx.ProviderHold == nil || defaultCtx.ProviderHold.Provider != "openai" {
		t.Fatalf("default openai task under openai breaker = status:%s context:%s; want deferred provider_hold openai", defaultTask.Status, defaultTask.Context)
	}

	// Workspace policy hold on openai still blocks custom:edge-openai:gpt-6.1-sol.
	if _, err := r.pool.Exec(ctx, `UPDATE workspace SET settings = '{"provider_holds":[{"provider":"openai","text":"policy hold"}]}'::jsonb WHERE id = $1`, r.workspaceID); err != nil {
		t.Fatal(err)
	}
	customAgent, err := q.GetAgent(ctx, customAgentID)
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := AgentReadiness(ctx, RuntimeLookup{Queries: q}, customAgent)
	if err != nil {
		t.Fatal(err)
	}
	if !verdict.Blocked() || verdict.Reason != dispatch.ReasonProviderHold {
		t.Fatalf("policy hold verdict for custom:edge-openai = %+v; want blocked provider_hold", verdict)
	}
}
