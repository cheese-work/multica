package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestNormalizeBreakerRoute(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"group-7", "group-7"},
		{"  Group-7 ", "group-7"},
		{"https://Relay.Example.com", "relay.example.com"},
		{"https://relay.example.com/", "relay.example.com"},
		{"https://relay.example.com:8443/v1/", "relay.example.com:8443~v1"},
		{"http://relay.example.com/a/b?key=secret#frag", "relay.example.com~a~b"},
		// Credentials never reach the key, URL form or bare form.
		{"https://user:pw@relay.example.com", "relay.example.com"},
		{"user:pw@relay.example.com", "relay.example.com"},
		{"weird label/with spaces", "weird-label~with-spaces"},
		{"@@@", ""},
		// Path boundaries survive: group/7 and group-7 are different routes.
		{"https://relay.test/group/7", "relay.test~group~7"},
		{"https://relay.test/group-7", "relay.test~group-7"},
		{"https://relay.test//group///7/", "relay.test~group~7"},
	}
	for _, tc := range cases {
		if got := NormalizeBreakerRoute(tc.in); got != tc.want {
			t.Errorf("NormalizeBreakerRoute(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	long := NormalizeBreakerRoute("a-very-long-route-" + string(repeatByte('x', 300)))
	if len(long) > maxBreakerRouteLen {
		t.Errorf("route length %d exceeds cap %d", len(long), maxBreakerRouteLen)
	}
}

// Two routes that differ only after the length cap must not share a key, and
// path-separated routes must not collide with dash-separated ones.
func TestNormalizeBreakerRouteKeepsRoutesDistinct(t *testing.T) {
	prefix := "https://relay.test/" + string(repeatByte('x', 120))
	a, b := NormalizeBreakerRoute(prefix+"/group/7"), NormalizeBreakerRoute(prefix+"/group/8")
	if a == b {
		t.Fatalf("long routes collapsed to one key %q", a)
	}
	if len(a) > maxBreakerRouteLen || len(b) > maxBreakerRouteLen {
		t.Fatalf("key length over cap: %d, %d", len(a), len(b))
	}
	if a != NormalizeBreakerRoute(prefix+"/group/7") {
		t.Fatal("long route key is not stable")
	}
	if NormalizeBreakerRoute("https://relay.test/group/7") == NormalizeBreakerRoute("https://relay.test/group-7") {
		t.Fatal("group/7 and group-7 share a key")
	}
}

func repeatByte(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func TestResolveAgentBreakerKey(t *testing.T) {
	cfg := func(s string) []byte { return []byte(s) }
	cases := []struct {
		name    string
		model   string
		config  []byte
		want    string
		wantOK  bool
		wantPro string
		wantRte string
	}{
		{"no route keeps plain provider", "claude-sonnet-5", nil, "anthropic", true, "anthropic", ""},
		{"empty config", "claude-sonnet-5", cfg(`{}`), "anthropic", true, "anthropic", ""},
		{"malformed config falls back", "claude-sonnet-5", cfg(`{not json`), "anthropic", true, "anthropic", ""},
		{"blank route falls back", "claude-sonnet-5", cfg(`{"provider_route":"  "}`), "anthropic", true, "anthropic", ""},
		{"non-string route falls back", "claude-sonnet-5", cfg(`{"provider_route":7}`), "anthropic", true, "anthropic", ""},
		{"label route", "claude-sonnet-5", cfg(`{"provider_route":"group-7"}`), "anthropic@group-7", true, "anthropic", "group-7"},
		{"url route is normalized", "claude-sonnet-5", cfg(`{"provider_route":"https://Relay.Example.com/v1"}`), "anthropic@relay.example.com~v1", true, "anthropic", "relay.example.com~v1"},
		{"openai route", "gpt-6.1-sol", cfg(`{"provider_route":"edge"}`), "openai@edge", true, "openai", "edge"},
		{"custom endpoint keeps its scope and adds route", "custom:edge-anthropic:claude-sonnet-5", cfg(`{"provider_route":"g1"}`), "custom:edge-anthropic@g1", true, "custom:edge-anthropic", "g1"},
		{"unknown model never resolves", "unknown-model-xyz", cfg(`{"provider_route":"g1"}`), "", false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ResolveAgentBreakerKey(tc.model, tc.config)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("ResolveAgentBreakerKey = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
			if !ok {
				return
			}
			provider, route := SplitBreakerKey(got)
			if provider != tc.wantPro || route != tc.wantRte {
				t.Fatalf("SplitBreakerKey(%q) = (%q, %q), want (%q, %q)", got, provider, route, tc.wantPro, tc.wantRte)
			}
		})
	}
}

// A route-scoped key must never be judged by the gateway-wide recovery probe:
// the gateway can be healthy while one route is down.
func TestRouteScopedKeyIsNotSupportedByGatewayProbe(t *testing.T) {
	p := &HTTPProviderFailureProbe{model: "m", inferToken: "t", messagesURL: "http://x/v1/messages"}
	if !p.SupportsProvider("anthropic") {
		t.Fatal("plain anthropic must stay supported")
	}
	if p.SupportsProvider("anthropic@group-7") {
		t.Fatal("route-scoped key must fall back to the canary")
	}
}

func TestProviderBreakerRouteIsolation(t *testing.T) {
	r := newBreakerRig(t)
	ctx := context.Background()
	q := db.New(r.pool)
	svc := NewTaskService(q, r.pool, nil, events.New())

	newAgent := func(name, config string) pgtype.UUID {
		t.Helper()
		var id pgtype.UUID
		if err := r.pool.QueryRow(ctx, `
			INSERT INTO agent (workspace_id, name, runtime_mode, runtime_config, runtime_id, visibility,
				max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, model)
			SELECT workspace_id, $2, runtime_mode, $3::jsonb, runtime_id, visibility,
				max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, 'claude-sonnet-5'
			FROM agent WHERE id=$1 RETURNING id`, r.agentID, name, config).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	newIssue := func(agentID pgtype.UUID) pgtype.UUID {
		t.Helper()
		var id pgtype.UUID
		if err := r.pool.QueryRow(ctx, `
			INSERT INTO issue (workspace_id, number, title, creator_type, creator_id, assignee_type, assignee_id, priority)
			SELECT workspace_id, (SELECT COALESCE(max(number), 0) + 1 FROM issue WHERE workspace_id = i.workspace_id), 'route issue', creator_type, creator_id, 'agent', $2, priority
			FROM issue i WHERE id=$1 RETURNING id`, r.issue, agentID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	routeA := newAgent("route-a-agent", `{"provider_route":"group-7"}`)
	routeB := newAgent("route-b-agent", `{"provider_route":"group-9"}`)
	plain := newAgent("plain-agent", `{}`)

	enqueue := func(agentID pgtype.UUID) db.AgentTaskQueue {
		t.Helper()
		issue, err := q.GetIssue(ctx, newIssue(agentID))
		if err != nil {
			t.Fatal(err)
		}
		task, err := svc.EnqueueTaskForIssue(ctx, issue)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}

	// Queue route A work while its breaker is closed, then trip only route A.
	queuedA := enqueue(routeA)
	if queuedA.Status != "queued" {
		t.Fatalf("route A task before the trip = %s, want queued", queuedA.Status)
	}
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO provider_breaker (workspace_id, provider, state, opened_at, next_probe_at, cool_off_s)
		VALUES ($1, 'anthropic@group-7', 'open', now(), now() + interval '1 hour', 300)`, r.workspaceID); err != nil {
		t.Fatal(err)
	}
	if claimed, err := svc.ClaimTask(ctx, routeA); err != nil || claimed != nil {
		t.Fatalf("route A claim = %v, %v; want no claim while its breaker is open", claimed, err)
	}
	var stillQueued string
	if err := r.pool.QueryRow(ctx, `SELECT status FROM agent_task_queue WHERE id=$1`, queuedA.ID).Scan(&stillQueued); err != nil || stillQueued != "queued" {
		t.Fatalf("route A task after refused claim = %q, %v; want still queued", stillQueued, err)
	}

	// Work that arrives after the trip is held with the route-scoped marker.
	// (A second pending task for the same agent needs a fresh issue: newIssue does that.)
	held := enqueue(routeA)
	var holdCtx struct {
		ProviderHold *struct {
			Provider string `json:"provider"`
		} `json:"provider_hold"`
	}
	if err := json.Unmarshal(held.Context, &holdCtx); err != nil {
		t.Fatal(err)
	}
	if held.Status != "deferred" || holdCtx.ProviderHold == nil || holdCtx.ProviderHold.Provider != "anthropic@group-7" {
		t.Fatalf("route A task = status:%s context:%s; want deferred with provider_hold anthropic@group-7", held.Status, held.Context)
	}

	for name, agentID := range map[string]pgtype.UUID{"route B": routeB, "unscoped": plain} {
		task := enqueue(agentID)
		if task.Status != "queued" {
			t.Fatalf("%s task status = %s, want queued (route A breaker must not hold it)", name, task.Status)
		}
		claimed, err := svc.ClaimTask(ctx, agentID)
		if err != nil || claimed == nil || claimed.ID != task.ID {
			t.Fatalf("%s claim = %v, %v; want %s claimed", name, claimed, err, util.UUIDToString(task.ID))
		}
	}

	// Readiness mirrors the claim gate.
	agentA, err := q.GetAgent(ctx, routeA)
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := AgentReadiness(ctx, RuntimeLookup{Queries: q}, agentA)
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Reason != dispatch.ReasonProviderBreaker {
		t.Fatalf("route A readiness = %+v, want waitable", verdict)
	}
	agentB, err := q.GetAgent(ctx, routeB)
	if err != nil {
		t.Fatal(err)
	}
	if verdict, err = AgentReadiness(ctx, RuntimeLookup{Queries: q}, agentB); err != nil || verdict.Reason == dispatch.ReasonProviderBreaker {
		t.Fatalf("route B readiness = %+v, %v; want not held", verdict, err)
	}
}

// Failures on route A must trip only route A, and route B successes must not
// mask them.
func TestProviderBreakerTripIsScopedToRoute(t *testing.T) {
	r := newBreakerRig(t)
	ctx := context.Background()
	q := db.New(r.pool)
	if _, err := r.pool.Exec(ctx, `UPDATE agent SET model='claude-sonnet-5', runtime_config='{"provider_route":"group-7"}'::jsonb WHERE id=$1`, r.agentID); err != nil {
		t.Fatal(err)
	}
	var routeB pgtype.UUID
	if err := r.pool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, name, runtime_mode, runtime_config, runtime_id, visibility,
			max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, model)
		SELECT workspace_id, 'route-b-agent', runtime_mode, '{"provider_route":"group-9"}'::jsonb, runtime_id, visibility,
			max_concurrent_tasks, owner_id, instructions, custom_env, custom_args, model
		FROM agent WHERE id=$1 RETURNING id`, r.agentID).Scan(&routeB); err != nil {
		t.Fatal(err)
	}
	// Route B completes work throughout; route A fails.
	for i := 0; i < 12; i++ {
		ago := time.Duration(i+1) * 10 * time.Second
		if _, err := r.pool.Exec(ctx, `
			INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, attempt, max_attempts, completed_at)
			VALUES ($1, $2, $3, 'completed', 0, 1, 3, now() - make_interval(secs => $4::float8))`, routeB, r.runtimeID, r.issue, ago.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	var last db.AgentTaskQueue
	for i := 0; i < 12; i++ {
		id := r.task(t, "failed", "agent_error.provider_server_error", time.Duration(i+1)*10*time.Second)
		var err error
		if last, err = q.GetAgentTask(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := recordProviderServerFailure(ctx, q, last); err != nil {
		t.Fatal(err)
	}
	rows, err := q.ListProviderBreakers(ctx, r.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, row := range rows {
		states[row.Provider] = row.State
	}
	if states["anthropic@group-7"] != "open" {
		t.Fatalf("route A breaker state = %q (all: %v), want open", states["anthropic@group-7"], states)
	}
	if st, ok := states["anthropic"]; ok && st != "closed" {
		t.Fatalf("unscoped anthropic breaker = %q, want untouched", st)
	}
	if st, ok := states["anthropic@group-9"]; ok && st != "closed" {
		t.Fatalf("route B breaker = %q, want untouched", st)
	}
}

// Same-route success evidence: only a success on the failed task's own route
// counts. A later success on a sibling route, or the unscoped key, is not
// evidence that route A recovered.
func TestProviderSuccessAfterIsScopedToRoute(t *testing.T) {
	r := newBreakerRig(t)
	ctx := context.Background()
	q := db.New(r.pool)
	if _, err := r.pool.Exec(ctx, `UPDATE agent SET model='claude-sonnet-5', runtime_config='{"provider_route":"group-7"}'::jsonb WHERE id=$1`, r.agentID); err != nil {
		t.Fatal(err)
	}
	failedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	failed := r.task(t, "failed", "agent_error.provider_server_error", time.Hour)

	setClosed := func(provider string) {
		t.Helper()
		if _, err := r.pool.Exec(ctx, `
			INSERT INTO provider_breaker (workspace_id, provider, state, cool_off_s, last_success_at)
			VALUES ($1, $2, 'closed', 300, now() - interval '1 minute')
			ON CONFLICT (workspace_id, provider) DO UPDATE SET state='closed', last_success_at=EXCLUDED.last_success_at`,
			r.workspaceID, provider); err != nil {
			t.Fatal(err)
		}
	}

	setClosed("anthropic@group-9")
	setClosed("anthropic")
	if _, ok, err := providerSuccessAfter(ctx, q, failed, failedAt); err != nil || ok {
		t.Fatalf("success on another route counted as evidence: ok=%v err=%v", ok, err)
	}
	setClosed("anthropic@group-7")
	if _, ok, err := providerSuccessAfter(ctx, q, failed, failedAt); err != nil || !ok {
		t.Fatalf("same-route success not counted: ok=%v err=%v", ok, err)
	}
}
