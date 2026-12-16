package db

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// CHE-11953 (superseding CHE-11431): ListDecisionWakeCandidates runs every 5s
// on C00. Without a partial index on decision_request(decision_intent_id)
// WHERE status <> 'cancelled', each candidate intent loops through a full
// sequential scan of ~6,800+ decision_request rows (~71k–184k seq tuples/s).
const (
	decisionPlanHistoricalRows = 6600
	decisionPlanPendingIntents = 100
	decisionPlanReadyIntents   = 3
	// With idx_decision_request_live_intent, each intent probes only its own
	// member requests (observed ~15.5k rows, ~1.2k buffers, ~6.4ms); without it,
	// 103 intents x ~6,800 rows = ~713,800 rows and ~26.9k buffers.
	decisionPlanMaxRowsExamined = 25000
	decisionPlanMaxBuffers      = 5000
	decisionPlanMaxDuration     = 50 * time.Millisecond
)

type decisionWakeSeed struct {
	readyRequestIDs map[string]bool
}

func seedDecisionWakeCandidatesPlan(ctx context.Context, t *testing.T, tx pgx.Tx) decisionWakeSeed {
	t.Helper()
	var ws, agentID, userID, chatID string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('che11953', 'che11953-decision-plan', 'D95') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (id, workspace_id, name, runtime_mode) VALUES (gen_random_uuid(), $1::uuid, 'd95-agent', 'local') RETURNING id::text`, ws).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO "user" (id, name, email) VALUES (gen_random_uuid(), 'd95-user', 'd95@example.com') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&chatID); err != nil {
		t.Fatal(err)
	}

	totalIssues := decisionPlanPendingIntents + decisionPlanReadyIntents + 1
	if _, err := tx.Exec(ctx, `
		INSERT INTO issue (id, workspace_id, title, creator_type, creator_id, number)
		SELECT gen_random_uuid(), $1::uuid, 'issue-' || g, 'agent', $2::uuid, g
		FROM generate_series(1, $3::int) g`, ws, agentID, totalIssues); err != nil {
		t.Fatalf("seed issues: %v", err)
	}

	// Historical cancelled/open requests matching C00's ~6,800 decision_request cardinality.
	if _, err := tx.Exec(ctx, `
		INSERT INTO decision_request (
			workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id,
			escalation_class, status, origin, authority, kind
		)
		SELECT $1::uuid, (SELECT id FROM issue WHERE workspace_id = $1::uuid AND number = 1),
		       $2::uuid, $3::uuid, $4::uuid, 'reversible',
		       CASE WHEN g % 4 = 0 THEN 'open' ELSE 'cancelled' END,
		       'asked', 'human', 'decision'
		FROM generate_series(1, $5::int) g`,
		ws, agentID, userID, chatID, decisionPlanHistoricalRows); err != nil {
		t.Fatalf("seed historical decision_request: %v", err)
	}

	// Pending sealed intents: 1 answered member (ready answer) + 1 open member.
	// The outer query finds the answered member and MUST evaluate the member
	// NOT EXISTS subplan via idx_decision_request_live_intent for each intent.
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE d95_pending_intent ON COMMIT DROP AS
		SELECT gen_random_uuid() AS intent_id,
		       (SELECT id FROM issue WHERE workspace_id = $1::uuid AND number = g + 1) AS issue_id,
		       gen_random_uuid() AS answered_req_id,
		       g
		FROM generate_series(1, $2::int) g`, ws, decisionPlanPendingIntents); err != nil {
		t.Fatalf("seed pending temp: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO decision_intent (id, workspace_id, issue_id, task_id, agent_id, comment_id, expires_at, sealed_at)
		SELECT intent_id, $1::uuid, issue_id, gen_random_uuid(), $2::uuid, gen_random_uuid(), now() + interval '1 day', now() - interval '1 minute'
		FROM d95_pending_intent`, ws, agentID); err != nil {
		t.Fatalf("seed pending intents: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO decision_request (
			id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id,
			escalation_class, status, origin, authority, kind, decision_intent_id
		)
		SELECT answered_req_id, $1::uuid, issue_id, $2::uuid, $3::uuid, $4::uuid,
		       'reversible', 'answered', 'asked', 'human', 'decision', intent_id
		FROM d95_pending_intent
		UNION ALL
		SELECT gen_random_uuid(), $1::uuid, issue_id, $2::uuid, $3::uuid, $4::uuid,
		       'reversible', 'open', 'asked', 'human', 'decision', intent_id
		FROM d95_pending_intent`, ws, agentID, userID, chatID); err != nil {
		t.Fatalf("seed pending members: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO decision_answer (
			decision_request_id, answered_by_user_id, answer_source, chat_message_ids,
			content_snapshot, effective_at, wake_at
		)
		SELECT answered_req_id, $1::uuid, 'card', '{}'::uuid[], 'ok', now() - interval '1 minute', now() - interval '10 seconds'
		FROM d95_pending_intent`, userID); err != nil {
		t.Fatalf("seed pending answers: %v", err)
	}

	// Ready sealed intents: 1 answered member (ready answer) + 1 cancelled member
	// (excluded by WHERE status <> 'cancelled'). These MUST be returned.
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE d95_ready_intent ON COMMIT DROP AS
		SELECT gen_random_uuid() AS intent_id,
		       (SELECT id FROM issue WHERE workspace_id = $1::uuid AND number = $2::int + 1 + g) AS issue_id,
		       gen_random_uuid() AS answered_req_id,
		       g
		FROM generate_series(1, $3::int) g`, ws, decisionPlanPendingIntents, decisionPlanReadyIntents); err != nil {
		t.Fatalf("seed ready temp: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO decision_intent (id, workspace_id, issue_id, task_id, agent_id, comment_id, expires_at, sealed_at)
		SELECT intent_id, $1::uuid, issue_id, gen_random_uuid(), $2::uuid, gen_random_uuid(), now() + interval '1 day', now() - interval '1 minute'
		FROM d95_ready_intent`, ws, agentID); err != nil {
		t.Fatalf("seed ready intents: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO decision_request (
			id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id,
			escalation_class, status, origin, authority, kind, decision_intent_id
		)
		SELECT answered_req_id, $1::uuid, issue_id, $2::uuid, $3::uuid, $4::uuid,
		       'reversible', 'answered', 'asked', 'human', 'decision', intent_id
		FROM d95_ready_intent
		UNION ALL
		SELECT gen_random_uuid(), $1::uuid, issue_id, $2::uuid, $3::uuid, $4::uuid,
		       'reversible', 'cancelled', 'asked', 'human', 'decision', intent_id
		FROM d95_ready_intent`, ws, agentID, userID, chatID); err != nil {
		t.Fatalf("seed ready members: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO decision_answer (
			decision_request_id, answered_by_user_id, answer_source, chat_message_ids,
			content_snapshot, effective_at, wake_at
		)
		SELECT answered_req_id, $1::uuid, 'card', '{}'::uuid[], 'ok', now() - interval '1 minute', now() - interval '10 seconds'
		FROM d95_ready_intent`, userID); err != nil {
		t.Fatalf("seed ready answers: %v", err)
	}

	readyIDs := make(map[string]bool, decisionPlanReadyIntents)
	rows, err := tx.Query(ctx, `SELECT answered_req_id::text FROM d95_ready_intent`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		readyIDs[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()

	for _, table := range []string{"decision_request", "decision_intent", "decision_answer", "decision_wait", "issue"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+table); err != nil {
			t.Fatal(err)
		}
	}
	return decisionWakeSeed{readyRequestIDs: readyIDs}
}

func formatUUIDBytes(u pgtype.UUID) string {
	b := u.Bytes
	const hex = "0123456789abcdef"
	buf := make([]byte, 36)
	buf[8], buf[13], buf[18], buf[23] = '-', '-', '-', '-'
	dst := [16]int{0, 2, 4, 6, 9, 11, 14, 16, 19, 21, 24, 26, 28, 30, 32, 34}
	for i, pos := range dst {
		buf[pos] = hex[b[i]>>4]
		buf[pos+1] = hex[b[i]&0x0f]
	}
	return string(buf)
}

func TestListDecisionWakeCandidatesUsesLiveIntentIndexAndBoundedWork(t *testing.T) {
	ctx, tx := oracleTx(t)
	seed := seedDecisionWakeCandidatesPlan(ctx, t, tx)

	// Verify behavioral correctness: only the ready intent members return,
	// excluding pending intents and treating cancelled siblings as settled.
	got, err := New(tx).ListDecisionWakeCandidates(ctx, 100)
	if err != nil {
		t.Fatalf("ListDecisionWakeCandidates: %v", err)
	}
	if len(got) < decisionPlanReadyIntents {
		t.Fatalf("ListDecisionWakeCandidates returned %d rows, want at least %d", len(got), decisionPlanReadyIntents)
	}
	seenReady := 0
	for _, r := range got {
		if seed.readyRequestIDs[formatUUIDBytes(r.ID)] {
			seenReady++
		}
	}
	if seenReady != decisionPlanReadyIntents {
		t.Fatalf("returned %d of %d seeded ready intent requests (total=%d)", seenReady, decisionPlanReadyIntents, len(got))
	}

	// Verify the planner picks idx_decision_request_live_intent.
	rows, err := tx.Query(ctx, "EXPLAIN "+listDecisionWakeCandidates, int32(100))
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if !strings.Contains(plan.String(), "idx_decision_request_live_intent") {
		t.Fatalf("plan does not use idx_decision_request_live_intent:\n%s", plan.String())
	}

	start := time.Now()
	indexed, raw, err := explainOracle(ctx, tx, listDecisionWakeCandidates, int32(100))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("indexed: rows=%d (bound %d), buffers=%d (bound %d), elapsed=%s\n%s",
		indexed.rowsExamined, decisionPlanMaxRowsExamined, indexed.buffers, decisionPlanMaxBuffers, elapsed, raw)
	if indexed.rowsExamined > decisionPlanMaxRowsExamined {
		t.Errorf("rows examined %d, want at most %d", indexed.rowsExamined, decisionPlanMaxRowsExamined)
	}
	if indexed.buffers > decisionPlanMaxBuffers {
		t.Errorf("shared buffers %d, want at most %d", indexed.buffers, decisionPlanMaxBuffers)
	}
	if elapsed > decisionPlanMaxDuration {
		t.Errorf("query elapsed %s, want at most %s", elapsed, decisionPlanMaxDuration)
	}

	// Negative control: drop idx_decision_request_live_intent inside the rolled-back
	// transaction and confirm the member subplan blows past 10x the row bound.
	if _, err := tx.Exec(ctx, `DROP INDEX idx_decision_request_live_intent`); err != nil {
		t.Fatal(err)
	}
	control, _, err := explainOracle(ctx, tx, listDecisionWakeCandidates, int32(100))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("without idx_decision_request_live_intent: rows=%d, buffers=%d", control.rowsExamined, control.buffers)
	if control.rowsExamined <= 10*decisionPlanMaxRowsExamined {
		t.Fatalf("control rows examined %d did not exceed %d: oracle cannot distinguish indexed vs unindexed plan",
			control.rowsExamined, 10*decisionPlanMaxRowsExamined)
	}
}
