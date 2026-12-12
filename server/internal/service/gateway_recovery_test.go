package service

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/events"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestGatewayFailureBlocksFreshDispatchUntilCooldown(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
	fixture := dbfx.New(pool, workspaceID, userID)
	var runtimeID string
	if err := pool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	failedID := fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "failed",
		"failure_reason": "agent_error.provider_server_error",
		"error":          "unexpected status 503 Service Unavailable", "completed_at": dbfx.Raw("now()"),
	})
	freshIssueID := fixture.Issue(t, "fresh leader dispatch", dbfx.Cols{
		"assignee_type": "agent", "assignee_id": agentID,
	})
	queuedID := fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "issue_id": freshIssueID, "status": "queued",
	})
	queries := db.New(pool)
	svc := &TaskService{Queries: queries, TxStarter: pool, Bus: events.New()}
	claimed, err := svc.ClaimTask(ctx, util.MustParseUUID(agentID))
	if err != nil {
		t.Fatal(err)
	}
	if claimed != nil {
		t.Fatalf("gateway cooldown claimed fresh task %s, want nil", util.UUIDToString(claimed.ID))
	}
	queued, err := queries.GetAgentTask(ctx, util.MustParseUUID(queuedID))
	if err != nil || queued.Status != "queued" || queued.FailureReason.Valid {
		t.Fatalf("queued work must survive cooldown: task=%+v err=%v", queued, err)
	}
	fixture.Exec(t, `UPDATE agent_task_queue SET completed_at = now() - interval '11 minutes' WHERE id = $1`, failedID)
	claimed, err = svc.ClaimTask(ctx, util.MustParseUUID(agentID))
	if err != nil || claimed == nil || claimed.ID != util.MustParseUUID(queuedID) {
		t.Fatalf("same queued task must be claimable after cooldown: task=%+v err=%v", claimed, err)
	}
}

func TestGatewayFailureConsecutive5xxBackoffAndReset(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, _ := seedAttributionFixture(t, pool)
	fixture := dbfx.New(pool, workspaceID, userID)
	var runtimeID string
	if err := pool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	svc := &TaskService{Queries: db.New(pool), TxStarter: pool, Bus: events.New()}
	agentUUID := util.MustParseUUID(agentID)

	clearTerminal := func() {
		t.Helper()
		fixture.Exec(t, `DELETE FROM agent_task_queue WHERE agent_id = $1`, agentID)
	}
	insertOutcome := func(status, reason, ago string) string {
		t.Helper()
		cols := dbfx.Cols{
			"runtime_id":   runtimeID,
			"status":       status,
			"completed_at": dbfx.Raw("now() - interval '" + ago + "'"),
		}
		if reason != "" {
			cols["failure_reason"] = reason
		}
		return fixture.Task(t, agentID, cols)
	}
	queueAndClaim := func(wantClaimed bool, desc string) {
		t.Helper()
		issueID := fixture.Issue(t, desc, dbfx.Cols{"assignee_type": "agent", "assignee_id": agentID})
		queuedID := fixture.Task(t, agentID, dbfx.Cols{"runtime_id": runtimeID, "issue_id": issueID, "status": "queued"})
		claimed, err := svc.ClaimTask(ctx, agentUUID)
		if err != nil {
			t.Fatalf("%s: ClaimTask: %v", desc, err)
		}
		if wantClaimed {
			if claimed == nil || claimed.ID != util.MustParseUUID(queuedID) {
				t.Fatalf("%s: claimed = %+v, want %s", desc, claimed, queuedID)
			}
			// Mark claimed task cancelled so it does not affect subsequent terminal-outcome checks or concurrency cap.
			fixture.Exec(t, `UPDATE agent_task_queue SET status = 'cancelled', completed_at = now() WHERE id = $1`, queuedID)
			return
		}
		if claimed != nil {
			t.Fatalf("%s: claimed %s during cooldown, want nil", desc, util.UUIDToString(claimed.ID))
		}
		fixture.Exec(t, `DELETE FROM agent_task_queue WHERE id = $1`, queuedID)
	}

	t.Run("1st 5xx -> 15s cooldown", func(t *testing.T) {
		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "10 seconds")
		queueAndClaim(false, "1st 5xx at 10s held")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "16 seconds")
		queueAndClaim(true, "1st 5xx at 16s claimable")
	})

	t.Run("2nd consecutive 5xx -> 60s cooldown", func(t *testing.T) {
		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "90 seconds")
		insertOutcome("failed", "agent_error.provider_server_error", "30 seconds")
		queueAndClaim(false, "2nd 5xx at 30s held")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "120 seconds")
		insertOutcome("failed", "agent_error.provider_server_error", "61 seconds")
		queueAndClaim(true, "2nd 5xx at 61s claimable")
	})

	t.Run("3rd+ consecutive 5xx -> 5m cap", func(t *testing.T) {
		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "8 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "6 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "4 minutes 50 seconds")
		queueAndClaim(false, "3rd 5xx at 4m50s held")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "10 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "8 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "7 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "5 minutes 1 second")
		queueAndClaim(true, "4th 5xx at 5m1s claimable (capped at 5m)")
	})

	t.Run("completed run resets counter to 0", func(t *testing.T) {
		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "30 seconds")
		insertOutcome("failed", "agent_error.provider_server_error", "20 seconds")
		insertOutcome("failed", "agent_error.provider_server_error", "10 seconds")
		insertOutcome("completed", "", "2 seconds")
		queueAndClaim(true, "completed run immediately clears 5xx cooldown")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "5 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "4 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "3 minutes")
		insertOutcome("completed", "", "2 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "16 seconds")
		queueAndClaim(true, "post-completed 5xx resets to 15s (claimable at 16s)")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "5 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "4 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "3 minutes")
		insertOutcome("completed", "", "2 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "5 seconds")
		queueAndClaim(false, "post-completed 5xx still holds for 15s")
	})

	t.Run("non-gateway errors unchanged", func(t *testing.T) {
		clearTerminal()
		insertOutcome("failed", "agent_error.provider_server_error", "20 seconds")
		insertOutcome("completed", "", "10 seconds")
		insertOutcome("failed", "agent_error.provider_network", "2 seconds")
		queueAndClaim(true, "provider_network does not trigger cooldown")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_capacity_or_rate_limit", "9 minutes")
		queueAndClaim(false, "429 still holds within 10m")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_capacity_or_rate_limit", "10 minutes 5 seconds")
		queueAndClaim(true, "429 releases after 10m")

		clearTerminal()
		insertOutcome("failed", "agent_error.provider_capacity_or_rate_limit", "3 minutes")
		insertOutcome("failed", "agent_error.provider_server_error", "20 seconds")
		queueAndClaim(false, "429 10m hold still applies even after 1st 5xx 15s cooldown elapsed")
	})
}

func TestResponseProtectionFailTaskStopsRetryAndRejectsSession(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
	fixture := dbfx.New(pool, workspaceID, userID)
	var runtimeID string
	if err := pool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "completed",
		"session_id": "poisoned-session", "completed_at": dbfx.Raw("now() - interval '1 minute'"),
	})
	taskID := fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "running",
		"session_id": "poisoned-session", "attempt": 1, "max_attempts": 3,
	})
	queries := db.New(pool)
	svc := &TaskService{Queries: queries, TxStarter: pool, Bus: events.New()}
	errText := "stream disconnected before completion: response protection is unavailable"
	failed, err := svc.FailTask(ctx, util.MustParseUUID(taskID), errText, "poisoned-session", "", "", "agent_error.provider_network", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if failed.FailureReason.String != "api_invalid_request" {
		t.Errorf("failure reason = %q, want api_invalid_request", failed.FailureReason.String)
	}
	var retries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id = $1`, taskID).Scan(&retries); err != nil {
		t.Fatal(err)
	}
	if retries != 0 {
		t.Errorf("response protection failure created %d automatic retries, want 0", retries)
	}
	if !ResumeUnsafeFailure("agent_error.provider_network", errText) {
		t.Error("manual rerun must reject the poisoned session even for legacy rows")
	}
	prior, err := queries.GetLastTaskSession(ctx, db.GetLastTaskSessionParams{
		AgentID: util.MustParseUUID(agentID), IssueID: util.MustParseUUID(issueID),
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("next task must not resume poisoned session: session=%q err=%v", prior.SessionID.String, err)
	}
	fixture.Cleanup(t, `DELETE FROM agent_task_queue WHERE parent_task_id = $1`, taskID)
}

func TestResponseProtectionLegacySessionSelection(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
	fixture := dbfx.New(pool, workspaceID, userID)
	var runtimeID string
	if err := pool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "completed", "session_id": "older-distinct-session",
		"completed_at": dbfx.Raw("now() - interval '2 minutes'"),
	})
	fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "completed", "session_id": "legacy-poisoned",
		"completed_at": dbfx.Raw("now() - interval '1 minute'"),
	})
	failedID := fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "failed", "session_id": "legacy-poisoned",
		"failure_reason": "agent_error.provider_network", "completed_at": dbfx.Raw("now()"),
		"error": "stream disconnected before completion: RESPONSE PROTECTION IS UNAVAILABLE",
	})
	prior, err := db.New(pool).GetLastTaskSession(ctx, db.GetLastTaskSessionParams{
		AgentID: util.MustParseUUID(agentID), IssueID: util.MustParseUUID(issueID),
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("legacy poisoned session is resumable: session=%q err=%v", prior.SessionID.String, err)
	}
	queries := db.New(pool)
	parent, err := queries.GetAgentTask(ctx, util.MustParseUUID(failedID))
	if err != nil {
		t.Fatal(err)
	}
	svc := &TaskService{Queries: queries, TxStarter: pool, Bus: events.New()}
	fixture.Cleanup(t, `DELETE FROM agent_task_queue WHERE parent_task_id = $1`, failedID)
	child, err := svc.MaybeRetryFailedTask(ctx, parent)
	if err != nil || child != nil {
		t.Errorf("sweeper must not retry a legacy poisoned failure: child=%+v err=%v", child, err)
	}
}

func TestGatewayFailureCooldownDoesNotBlockOtherAgent(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
	fixture := dbfx.New(pool, workspaceID, userID)
	var runtimeID string
	if err := pool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	otherAgentID := fixture.Agent(t, "another provider agent", runtimeID)
	fixture.Task(t, otherAgentID, dbfx.Cols{
		"runtime_id": runtimeID, "status": "failed", "failure_reason": "agent_error.provider_server_error",
		"error": "unexpected status 503 Service Unavailable", "completed_at": dbfx.Raw("now()"),
	})
	fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "status": "failed", "failure_reason": "agent_error.provider_server_error",
		"completed_at": dbfx.Raw("now() - interval '11 minutes'"),
	})
	fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "status": "failed", "failure_reason": "agent_error.provider_network",
		"error": "stream disconnected before completion", "completed_at": dbfx.Raw("now()"),
	})
	queuedID := fixture.Task(t, agentID, dbfx.Cols{"runtime_id": runtimeID, "issue_id": issueID})
	svc := &TaskService{Queries: db.New(pool), TxStarter: pool, Bus: events.New()}
	claimed, err := svc.ClaimTask(ctx, util.MustParseUUID(agentID))
	if err != nil || claimed == nil || claimed.ID != util.MustParseUUID(queuedID) {
		t.Fatalf("unaffected agent must still claim: task=%+v err=%v", claimed, err)
	}
}

// CHE-4965: a 429 on one run must hold every other queued claim of the agent for the
// cooldown, not only the failed run's own deferred retry. Otherwise each newer queued
// message is claimed straight into the saturated route and burns a full failing run.
func TestRateLimitFailureCooldownHoldsQueuedClaim(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, issueID := seedAttributionFixture(t, pool)
	fixture := dbfx.New(pool, workspaceID, userID)
	var runtimeID string
	if err := pool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatal(err)
	}
	fixture.Task(t, agentID, dbfx.Cols{
		"runtime_id": runtimeID, "status": "failed", "failure_reason": "agent_error.provider_capacity_or_rate_limit",
		"error": "API Error: Request rejected (429) · Upstream rate limit exceeded", "completed_at": dbfx.Raw("now()"),
	})
	queuedID := fixture.Task(t, agentID, dbfx.Cols{"runtime_id": runtimeID, "issue_id": issueID})
	svc := &TaskService{Queries: db.New(pool), TxStarter: pool, Bus: events.New()}
	claimed, err := svc.ClaimTask(ctx, util.MustParseUUID(agentID))
	if err != nil || claimed != nil {
		t.Fatalf("a 429 within the cooldown must hold the claim: task=%+v err=%v", claimed, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_task_queue SET completed_at = now() - interval '11 minutes' WHERE agent_id = $1 AND status = 'failed'`, agentID); err != nil {
		t.Fatal(err)
	}
	claimed, err = svc.ClaimTask(ctx, util.MustParseUUID(agentID))
	if err != nil || claimed == nil || claimed.ID != util.MustParseUUID(queuedID) {
		t.Fatalf("claim must resume after the cooldown: task=%+v err=%v", claimed, err)
	}
}

func TestResponseProtectionLegacyChatSessionSelection(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	workspaceID, userID, agentID, _ := seedAttributionFixture(t, pool)
	fixture := dbfx.New(pool, workspaceID, userID)
	chatID := fixture.Insert(t, "chat_session", dbfx.Cols{
		"workspace_id": workspaceID, "creator_id": userID, "agent_id": agentID, "title": "poisoned chat",
	})
	fixture.Task(t, agentID, dbfx.Cols{
		"chat_session_id": chatID, "status": "completed", "session_id": "older-distinct-chat-session",
		"completed_at": dbfx.Raw("now() - interval '2 minutes'"),
	})
	fixture.Task(t, agentID, dbfx.Cols{
		"chat_session_id": chatID, "status": "completed", "session_id": "legacy-chat",
		"completed_at": dbfx.Raw("now() - interval '1 minute'"),
	})
	fixture.Task(t, agentID, dbfx.Cols{
		"chat_session_id": chatID, "status": "failed", "session_id": "legacy-chat",
		"failure_reason": "agent_error.provider_network", "completed_at": dbfx.Raw("now()"),
		"error": "stream disconnected before completion: response protection is unavailable",
	})
	prior, err := db.New(pool).GetLastChatTaskSession(ctx, db.GetLastChatTaskSessionParams{ChatSessionID: util.MustParseUUID(chatID)})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("legacy poisoned chat is resumable: session=%q err=%v", prior.SessionID.String, err)
	}
}
