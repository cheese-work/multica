package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func reuseRow(agent string, reason string, stepChanged bool, n int32) db.GetSessionReuseStatsRow {
	return db.GetSessionReuseStatsRow{
		AgentID:     parseUUID(agent),
		Reason:      pgtype.Text{String: reason, Valid: true},
		StepChanged: stepChanged,
		RunCount:    n,
	}
}

func TestAggregateSessionReuse(t *testing.T) {
	const a, b = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	rows := []db.GetSessionReuseStatsRow{
		reuseRow(a, "resumed", true, 3),
		reuseRow(a, "resumed", false, 2),
		reuseRow(a, "claude_cache_ttl", true, 1),
		reuseRow(b, "no_prior_session", false, 4),
		reuseRow(b, "resumed", true, 5), // hidden agent: must not count
	}
	allowed := map[string]struct{}{a: {}, b: {}}
	delete(allowed, b)

	got := aggregateSessionReuse(rows, allowed, 48)
	if got.WindowHours != 48 || got.Total != 6 || got.Reused != 5 || got.Fresh != 1 {
		t.Fatalf("totals = %+v, want 48h total 6 reused 5 fresh 1", got)
	}
	if got.StepChanged.Total != 4 || got.StepChanged.Reused != 3 || got.StepChanged.Fresh != 1 {
		t.Fatalf("step_changed = %+v, want total 4 reused 3 fresh 1", got.StepChanged)
	}
	if got.Reasons["resumed"] != 5 || got.Reasons["claude_cache_ttl"] != 1 || len(got.Reasons) != 2 {
		t.Fatalf("reasons = %v", got.Reasons)
	}

	all := aggregateSessionReuse(rows, map[string]struct{}{a: {}, b: {}}, 48)
	if all.Total != 15 || all.Reused != 10 || all.StepChanged.Reused != 8 {
		t.Fatalf("all-agents totals = %+v", all)
	}

	empty := aggregateSessionReuse(nil, allowed, 48)
	if empty.Total != 0 || empty.Reasons == nil {
		t.Fatalf("empty must be zero with a non-nil reasons map: %+v", empty)
	}
}

func TestParseSessionReuseHours(t *testing.T) {
	for in, want := range map[string]int32{"": 48, "24": 24, "0": 48, "-3": 48, "abc": 48, "99999": 720, "720": 720} {
		if got := parseSessionReuseHours(in); got != want {
			t.Errorf("parseSessionReuseHours(%q) = %d, want %d", in, got, want)
		}
	}
}

// TestGetSessionReuseStats_DB: several runs with recorded decisions aggregate
// into hit/miss counts, the step-change split and per-reason counts. The 48h
// window follows the claim (dispatch) time: a run queued earlier but claimed
// inside the window counts; runs dispatched before it, never-dispatched runs,
// unrecorded runs and other agents stay out.
func TestGetSessionReuseStats_DB(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentID := createHandlerTestAgent(t, "SessionReuseStatsAgent", []byte("[]"))
	otherAgentID := createHandlerTestAgent(t, "SessionReuseStatsOther", []byte("[]"))
	runtimeID := handlerTestRuntimeID(t)
	var issueID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, title, status, priority, creator_id, creator_type, number, position)
		VALUES ($1, 'session-reuse-stats-issue', 'todo', 'medium', $2, 'member', 92781, 0)
		RETURNING id
	`, testWorkspaceID, testUserID).Scan(&issueID); err != nil {
		t.Fatalf("create issue: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID) })

	add := func(agent, reason string, stepChanged bool, age string) {
		cols := testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID, "status": "completed",
			"created_at":    testutil.Raw("now() - interval '" + age + "'"),
			"dispatched_at": testutil.Raw("now() - interval '" + age + "'"),
		}
		if reason != "" {
			cols["session_resume_reason"] = reason
			cols["session_resume_step_changed"] = stepChanged
		}
		dbfx.Task(t, agent, cols)
	}
	add(agentID, "resumed", true, "1 hour")
	add(agentID, "resumed", true, "2 hours")
	add(agentID, "resumed", false, "3 hours")
	add(agentID, "claude_cache_ttl", true, "4 hours")
	add(agentID, "no_prior_session", false, "5 hours")
	add(agentID, "resumed", true, "60 hours") // outside the 48h window
	add(agentID, "", false, "1 hour")         // decision not recorded
	// Queued 60 hours ago but claimed 1 hour ago: counts in the 48h window,
	// because the window follows the claim (dispatch) time, not creation.
	dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "completed",
		"created_at":                  testutil.Raw("now() - interval '60 hours'"),
		"dispatched_at":               testutil.Raw("now() - interval '1 hour'"),
		"session_resume_reason":       "resumed",
		"session_resume_step_changed": true,
	})
	// Never dispatched (no claim yet): stays out.
	dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "queued",
		"session_resume_reason": "resumed", "session_resume_step_changed": true,
	})
	add(otherAgentID, "resumed", true, "1 hour")

	req := newRequest(http.MethodGet, "/api/session-reuse-stats?agent_id="+agentID, nil)
	var got SessionReuseStats
	testutil.Call(t, testHandler.GetSessionReuseStats, req).Want(http.StatusOK).JSON(&got)
	if got.WindowHours != 48 || got.Total != 6 || got.Reused != 4 || got.Fresh != 2 {
		t.Fatalf("totals = %+v, want 48h total 6 reused 4 fresh 2", got)
	}
	if got.StepChanged != (SessionReuseSplit{Total: 4, Reused: 3, Fresh: 1}) {
		t.Fatalf("step_changed = %+v, want total 4 reused 3 fresh 1", got.StepChanged)
	}
	if got.Reasons["resumed"] != 4 || got.Reasons["claude_cache_ttl"] != 1 || got.Reasons["no_prior_session"] != 1 {
		t.Fatalf("reasons = %v", got.Reasons)
	}
}
