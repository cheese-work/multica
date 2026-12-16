package handler

import (
	"context"
	"net/http"
	"sort"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestListProviderBreakersActiveProviders(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ws := dbfx.Workspace(t, "breaker union", "breaker-union-"+workflowTestSuffix())
	dbfx.Member(t, ws, testUserID, "owner")
	f := testutil.New(testPool, ws, testUserID)
	f.Agent(t, "active", "", testutil.Cols{"model": "gpt-5.5"})
	f.Agent(t, "duplicate", "", testutil.Cols{"model": "gpt-5.5"})
	f.Agent(t, "custom-agent", "", testutil.Cols{"model": "custom:edge-openai:gpt-6.1-sol"})
	f.Agent(t, "archived", "", testutil.Cols{"model": "gemini-4-carbon-high", "archived_at": testutil.Raw("now()")})
	f.Agent(t, "unresolved", "", testutil.Cols{"model": "unresolved-che-11594"})
	dbfx.Exec(t, `INSERT INTO provider_breaker (workspace_id, provider, state) VALUES ($1, 'unknown', 'open'), ($1, 'anthropic', 'open')`, ws)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM provider_breaker WHERE workspace_id=$1`, ws) })
	req := withURLParams(newRequest("GET", "/api/workspaces/"+ws+"/provider-breakers", nil), "id", ws)
	req.Header.Set("X-Workspace-ID", ws)
	var out struct {
		Breakers []providerBreakerResponse `json:"breakers"`
	}
	testutil.Call(t, testHandler.ListProviderBreakers, req).Want(http.StatusOK).JSON(&out)
	if len(out.Breakers) != 3 {
		t.Fatalf("breakers=%+v, want anthropic, custom:edge-openai, and openai", out.Breakers)
	}
	if !sort.SliceIsSorted(out.Breakers, func(i, j int) bool { return out.Breakers[i].Provider < out.Breakers[j].Provider }) {
		t.Fatalf("not sorted: %+v", out.Breakers)
	}
	if out.Breakers[0].Provider != "anthropic" || out.Breakers[0].State != "open" {
		t.Fatalf("persisted breaker=%+v", out.Breakers[0])
	}
	if out.Breakers[1].Provider != "custom:edge-openai" || out.Breakers[1].State != "closed" {
		t.Fatalf("synthesized custom breaker=%+v", out.Breakers[1])
	}
	b := out.Breakers[2]
	if b.Provider != "openai" || b.State != "closed" || b.FailureCount != 0 || b.TripEvidence == nil || len(b.TripEvidence) != 0 {
		t.Fatalf("synthesized breaker=%+v", b)
	}
}

// seedProviderBreaker inserts a breaker row in state and removes it and its audit rows afterwards.
func seedProviderBreaker(t *testing.T, provider, state string) {
	t.Helper()
	ctx := context.Background()
	cleanup := func() {
		testPool.Exec(ctx, `DELETE FROM provider_breaker_audit WHERE workspace_id = $1 AND provider = $2`, testWorkspaceID, provider)
		testPool.Exec(ctx, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = $2`, testWorkspaceID, provider)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := testPool.Exec(ctx, `
		INSERT INTO provider_breaker (workspace_id, provider, state, opened_at, next_probe_at)
		VALUES ($1, $2, $3, now(), now() + interval '5 minutes')`, testWorkspaceID, provider, state); err != nil {
		t.Fatalf("seed provider breaker: %v", err)
	}
}

func resetBreakerRequest(userID, provider string) *http.Request {
	req := newRequestAs(userID, "POST", "/api/workspaces/"+testWorkspaceID+"/provider-breakers/"+provider+"/reset", nil)
	return withURLParams(req, "id", testWorkspaceID, "provider", provider)
}

func breakerState(t *testing.T, provider string) string {
	t.Helper()
	var state string
	dbfx.QueryRow(t, `SELECT state FROM provider_breaker WHERE workspace_id = $1 AND provider = $2`, testWorkspaceID, provider).Scan(&state)
	return state
}

func breakerAuditCount(t *testing.T, provider, event string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM provider_breaker_audit WHERE workspace_id = $1 AND provider = $2 AND event = $3`, testWorkspaceID, provider, event)
}

// CHE-4381: reset is owner/admin only and leaves an audit row with who, when and the previous state.
func TestResetProviderBreaker(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const provider = "reset-test"
	seedProviderBreaker(t, provider, "open")

	memberID, _ := addWorkflowTestMember(t, "breaker-member")
	testutil.Call(t, testHandler.ResetProviderBreaker, resetBreakerRequest(memberID, provider)).Want(http.StatusForbidden)
	if got := breakerState(t, provider); got != "open" {
		t.Fatalf("member reset changed state to %q", got)
	}
	if n := breakerAuditCount(t, provider, "reset"); n != 0 {
		t.Fatalf("refused reset wrote %d audit rows", n)
	}

	adminID := dbfx.User(t, "Breaker Admin", "breaker-admin-"+workflowTestSuffix()+"@example.com")
	dbfx.Member(t, testWorkspaceID, adminID, "admin")
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM member WHERE user_id = $1`, adminID)
		testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, adminID)
	})
	testutil.Call(t, testHandler.ResetProviderBreaker, resetBreakerRequest(adminID, provider)).Want(http.StatusOK)
	if got := breakerState(t, provider); got != "closed" {
		t.Fatalf("admin reset left state %q", got)
	}

	var event, previous, next, actor string
	dbfx.QueryRow(t, `SELECT event, previous_state, new_state, actor_id::text FROM provider_breaker_audit WHERE workspace_id = $1 AND provider = $2`,
		testWorkspaceID, provider).Scan(&event, &previous, &next, &actor)
	if event != "reset" || previous != "open" || next != "closed" || actor != adminID {
		t.Fatalf("audit row = %s %s->%s by %s, want reset open->closed by %s", event, previous, next, actor, adminID)
	}
}

func TestListProviderBreakers(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const provider = "list-test"
	seedProviderBreaker(t, provider, "open")
	var canaryID string
	dbfx.QueryRow(t, `INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority) SELECT id, runtime_id, 'running', 0 FROM agent WHERE workspace_id = $1 LIMIT 1 RETURNING id::text`, testWorkspaceID).Scan(&canaryID)
	if canaryID != "" {
		dbfx.Exec(t, `UPDATE provider_breaker SET state = 'half_open', canary_task_id = $3 WHERE workspace_id = $1 AND provider = $2`, testWorkspaceID, provider, canaryID)
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id = $1`, canaryID) })
	}
	req := withURLParams(newRequest("GET", "/api/workspaces/"+testWorkspaceID+"/provider-breakers", nil), "id", testWorkspaceID)
	var out struct {
		Breakers []providerBreakerResponse `json:"breakers"`
	}
	testutil.Call(t, testHandler.ListProviderBreakers, req).Want(http.StatusOK).JSON(&out)
	for _, b := range out.Breakers {
		if b.Provider == provider {
			if b.State != "half_open" || b.OpenedAt == nil || b.NextProbeAt == nil || b.TripEvidence == nil {
				t.Fatalf("breaker = %+v, want half_open with opened_at, next_probe_at and evidence list", b)
			}
			if canaryID != "" && (b.CanaryTaskID == nil || *b.CanaryTaskID != canaryID) {
				t.Fatalf("CanaryTaskID = %v, want %q", b.CanaryTaskID, canaryID)
			}
			return
		}
	}
	t.Fatalf("provider %q missing from %+v", provider, out.Breakers)
}

func TestListProviderBreakersClosedHidesStaleEvidence(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const provider = "stale-test"
	seedProviderBreaker(t, provider, "closed")
	if _, err := testPool.Exec(context.Background(),
		`UPDATE provider_breaker SET trip_evidence = ARRAY[gen_random_uuid(), gen_random_uuid()] WHERE workspace_id = $1 AND provider = $2`,
		testWorkspaceID, provider); err != nil {
		t.Fatalf("seed trip evidence: %v", err)
	}
	req := withURLParams(newRequest("GET", "/api/workspaces/"+testWorkspaceID+"/provider-breakers", nil), "id", testWorkspaceID)
	var out struct {
		Breakers []providerBreakerResponse `json:"breakers"`
	}
	testutil.Call(t, testHandler.ListProviderBreakers, req).Want(http.StatusOK).JSON(&out)
	for _, b := range out.Breakers {
		if b.Provider == provider {
			if b.FailureCount != 0 || len(b.TripEvidence) != 0 {
				t.Fatalf("closed breaker shows failure_count=%d evidence=%v, want none", b.FailureCount, b.TripEvidence)
			}
			return
		}
	}
	t.Fatalf("provider %q missing from %+v", provider, out.Breakers)
}

// Security gate (PR 1162): a machine credential bound to an owner/admin must not reset a breaker.
func TestResetProviderBreakerRejectsMachineCredentials(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const provider = "machine-test"
	for _, source := range []string{"task_token", "cloud_pat"} {
		t.Run(source, func(t *testing.T) {
			seedProviderBreaker(t, provider, "open")
			req := resetBreakerRequest(testUserID, provider)
			req.Header.Set("X-Actor-Source", source)
			testutil.Call(t, testHandler.ResetProviderBreaker, req).Want(http.StatusForbidden)
			if got := breakerState(t, provider); got != "open" {
				t.Fatalf("%s reset changed state to %q", source, got)
			}
			if n := breakerAuditCount(t, provider, "reset"); n != 0 {
				t.Fatalf("refused %s reset wrote %d audit rows", source, n)
			}
		})
	}
}

func TestListTasksByIssueSurfacesDeferredProviderHold(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ws := dbfx.Workspace(t, "deferred runs", "deferred-runs-"+workflowTestSuffix())
	dbfx.Member(t, ws, testUserID, "owner")
	f := testutil.New(testPool, ws, testUserID)
	rt := f.Runtime(t, "codex-rt")
	agentID := f.Agent(t, "codex-agent", "", testutil.Cols{"model": "gpt-6.1-sol", "runtime_id": rt})
	issueID := f.Issue(t, "held issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})
	dbfx.Exec(t, `INSERT INTO provider_breaker (workspace_id, provider, state, opened_at, next_probe_at) VALUES ($1, 'openai', 'open', now(), now() + interval '10 minutes')`, ws)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM provider_breaker WHERE workspace_id=$1`, ws) })

	taskID := f.Task(t, agentID, testutil.Cols{
		"runtime_id": rt,
		"issue_id":   issueID,
		"status":     "deferred",
		"context":    testutil.Raw(`jsonb_build_object('provider_hold', jsonb_build_object('provider', 'openai', 'since', now(), 'max_hold_until', now() + interval '6 hours'))`),
	})

	req := withURLParams(newRequest("GET", "/api/issues/"+issueID+"/task-runs", nil), "id", issueID)
	req.Header.Set("X-Workspace-ID", ws)
	var runs []AgentTaskResponse
	testutil.Call(t, testHandler.ListTasksByIssue, req).Want(http.StatusOK).JSON(&runs)
	if len(runs) != 1 || runs[0].ID != taskID {
		t.Fatalf("runs = %+v, want task %s", runs, taskID)
	}
	r := runs[0]
	if r.Status != "deferred" || r.WaitReason != "provider_breaker:openai" || r.HoldProvider != "openai" || r.HoldSince == nil || r.MaxHoldUntil == nil {
		t.Fatalf("deferred run missing hold metadata: %+v", r)
	}
}

// CHE-12421: the list shows the draining state and the last probe time and mode.
func TestListProviderBreakersShowsProbeFields(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const provider = "probe-fields-test"
	seedProviderBreaker(t, provider, "draining")
	dbfx.Exec(t, `UPDATE provider_breaker SET last_probe_at = now(), probe_mode = 'probe' WHERE workspace_id = $1 AND provider = $2`, testWorkspaceID, provider)
	req := withURLParams(newRequest("GET", "/api/workspaces/"+testWorkspaceID+"/provider-breakers", nil), "id", testWorkspaceID)
	var out struct {
		Breakers []providerBreakerResponse `json:"breakers"`
	}
	testutil.Call(t, testHandler.ListProviderBreakers, req).Want(http.StatusOK).JSON(&out)
	for _, b := range out.Breakers {
		if b.Provider == provider {
			if b.State != "draining" || b.LastProbeAt == nil || b.ProbeMode != "probe" {
				t.Fatalf("breaker = %+v, want draining with last_probe_at and probe_mode probe", b)
			}
			return
		}
	}
	t.Fatalf("provider %q missing from %+v", provider, out.Breakers)
}

// CHE-12422: route-scoped breakers list with their route label, and a
// route-scoped agent synthesizes a closed row under its own key.
func TestListProviderBreakersRouteScoped(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ws := dbfx.Workspace(t, "breaker route", "breaker-route-"+workflowTestSuffix())
	dbfx.Member(t, ws, testUserID, "owner")
	f := testutil.New(testPool, ws, testUserID)
	f.Agent(t, "plain", "", testutil.Cols{"model": "claude-sonnet-5"})
	f.Agent(t, "route-a", "", testutil.Cols{"model": "claude-sonnet-5", "runtime_config": testutil.Raw(`'{"provider_route":"group-7"}'::jsonb`)})
	f.Agent(t, "route-b", "", testutil.Cols{"model": "claude-sonnet-5", "runtime_config": testutil.Raw(`'{"provider_route":"group-9"}'::jsonb`)})
	dbfx.Exec(t, `INSERT INTO provider_breaker (workspace_id, provider, state) VALUES ($1, 'anthropic@group-7', 'open')`, ws)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM provider_breaker WHERE workspace_id=$1`, ws) })
	req := withURLParams(newRequest("GET", "/api/workspaces/"+ws+"/provider-breakers", nil), "id", ws)
	req.Header.Set("X-Workspace-ID", ws)
	var out struct {
		Breakers []providerBreakerResponse `json:"breakers"`
	}
	testutil.Call(t, testHandler.ListProviderBreakers, req).Want(http.StatusOK).JSON(&out)
	got := map[string]providerBreakerResponse{}
	for _, b := range out.Breakers {
		got[b.Provider] = b
	}
	if len(got) != 3 {
		t.Fatalf("breakers=%+v, want anthropic, anthropic@group-7 and anthropic@group-9", out.Breakers)
	}
	if b := got["anthropic@group-7"]; b.State != "open" || b.BaseProvider != "anthropic" || b.Route != "group-7" {
		t.Fatalf("route A breaker=%+v", b)
	}
	if b := got["anthropic@group-9"]; b.State != "closed" || b.BaseProvider != "anthropic" || b.Route != "group-9" {
		t.Fatalf("route B breaker=%+v", b)
	}
	if b := got["anthropic"]; b.State != "closed" || b.BaseProvider != "anthropic" || b.Route != "" {
		t.Fatalf("unscoped breaker=%+v", b)
	}
}

func TestResetProviderBreakerRouteScopedKey(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedProviderBreaker(t, "anthropic@group-7", "open")
	seedProviderBreaker(t, "anthropic", "open")
	req := withURLParams(newRequest("POST", "/api/workspaces/"+testWorkspaceID+"/provider-breakers/anthropic@group-7/reset", nil), "id", testWorkspaceID, "provider", "anthropic@group-7")
	testutil.Call(t, testHandler.ResetProviderBreaker, req).Want(http.StatusOK)
	var scoped, plain string
	if err := testPool.QueryRow(context.Background(), `SELECT state FROM provider_breaker WHERE workspace_id=$1 AND provider='anthropic@group-7'`, testWorkspaceID).Scan(&scoped); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(context.Background(), `SELECT state FROM provider_breaker WHERE workspace_id=$1 AND provider='anthropic'`, testWorkspaceID).Scan(&plain); err != nil {
		t.Fatal(err)
	}
	if scoped != "closed" || plain != "open" {
		t.Fatalf("after reset: scoped=%s plain=%s; want closed and untouched open", scoped, plain)
	}
}
