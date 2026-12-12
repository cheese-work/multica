package db

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const legacyListLatestRunContextForChatSessionsSQL = `
SELECT DISTINCT ON (t.chat_session_id) t.chat_session_id, t.context_tokens, t.context_window
FROM agent_task_queue t
JOIN chat_session cs ON cs.id = t.chat_session_id
WHERE t.chat_session_id = ANY($1::uuid[])
  AND t.status = 'completed'
  AND COALESCE(t.chat_compaction_epoch, 0) = cs.compaction_epoch
ORDER BY t.chat_session_id, t.completed_at DESC, t.id DESC
`

type che12146ExplainStats struct {
	detailedExplainStats
	relationRows map[string]float64
}

func sqlLiteral(arg any) string {
	switch v := arg.(type) {
	case pgtype.UUID:
		if !v.Valid {
			return "NULL::uuid"
		}
		return fmt.Sprintf("'%s'::uuid", formatUUIDBytes(v))
	case []pgtype.UUID:
		elems := make([]string, len(v))
		for i, u := range v {
			elems[i] = sqlLiteral(u)
		}
		return "ARRAY[" + strings.Join(elems, ",") + "]::uuid[]"
	default:
		panic(fmt.Sprintf("unsupported EXPLAIN EXECUTE arg type %T", arg))
	}
}

func runExplainPreparedWithMode(ctx context.Context, tx pgx.Tx, mode, stmtName, query string, args ...any) (che12146ExplainStats, []byte, error) {
	if _, err := tx.Exec(ctx, "SAVEPOINT sp_prepare_explain"); err != nil {
		return che12146ExplainStats{}, nil, err
	}
	defer func() {
		_, _ = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_prepare_explain")
	}()
	if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = "+mode); err != nil {
		return che12146ExplainStats{}, nil, err
	}
	if _, err := tx.Exec(ctx, "PREPARE "+stmtName+" AS "+query); err != nil {
		return che12146ExplainStats{}, nil, err
	}
	defer func() {
		_, _ = tx.Exec(ctx, "DEALLOCATE "+stmtName)
	}()

	lits := make([]string, len(args))
	for i, arg := range args {
		lits[i] = sqlLiteral(arg)
	}
	execSQL := "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE " + stmtName
	if len(lits) > 0 {
		execSQL += "(" + strings.Join(lits, ", ") + ")"
	}
	var raw []byte
	if err := tx.QueryRow(ctx, execSQL).Scan(&raw); err != nil {
		return che12146ExplainStats{}, nil, err
	}

	var plans []struct {
		Plan          map[string]any `json:"Plan"`
		ExecutionTime float64        `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		return che12146ExplainStats{}, raw, fmt.Errorf("parse explain json: %w: %s", err, raw)
	}
	st := che12146ExplainStats{
		relationRows: make(map[string]float64),
	}
	st.executionMs = plans[0].ExecutionTime
	num := func(m map[string]any, key string) float64 {
		v, _ := m[key].(float64)
		return v
	}
	st.totalCost = num(plans[0].Plan, "Total Cost")
	st.buffers = int64(num(plans[0].Plan, "Shared Hit Blocks") + num(plans[0].Plan, "Shared Read Blocks"))
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		loops := num(node, "Actual Loops")
		examined := (num(node, "Actual Rows") +
			num(node, "Rows Removed by Filter") +
			num(node, "Rows Removed by Index Recheck") +
			num(node, "Rows Removed by Join Filter")) * loops
		st.rowsExamined += examined
		if rel, _ := node["Relation Name"].(string); rel != "" {
			st.relationRows[rel] += examined
		}
		if node["Node Type"] == "Seq Scan" {
			if rel, _ := node["Relation Name"].(string); rel != "" {
				st.seqScans = append(st.seqScans, rel)
			}
		}
		if idx, _ := node["Index Name"].(string); idx != "" {
			st.indexes = append(st.indexes, idx)
		}
		subs, _ := node["Plans"].([]any)
		for _, sub := range subs {
			if m, ok := sub.(map[string]any); ok {
				walk(m)
			}
		}
	}
	walk(plans[0].Plan)
	return st, raw, nil
}

func TestCHE12146ListLatestRunContextForChatSessionsOracleAndBoundedPlan(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	var ws, ag, usr string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('che12146-chat', 'che12146-chat', 'C46') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode) VALUES ($1::uuid, 'c46-agent', 'local') RETURNING id::text`, ws).Scan(&ag); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('c46-user', 'c46@example.com') RETURNING id::text`).Scan(&usr); err != nil {
		t.Fatal(err)
	}

	// 1,200 sessions across epochs 0..2 with 15 historical tasks each (18,000 task rows),
	// matching C00's chat_session and agent_task_queue cardinality.
	seed := []string{
		fmt.Sprintf(`CREATE TEMP TABLE c46_sessions ON COMMIT DROP AS
			SELECT gen_random_uuid() AS id, g, (g %% 3)::bigint AS epoch
			FROM generate_series(1, 1200) g`),
		fmt.Sprintf(`INSERT INTO chat_session (id, workspace_id, agent_id, creator_id, compaction_epoch)
			SELECT id, '%s'::uuid, '%s'::uuid, '%s'::uuid, epoch FROM c46_sessions`, ws, ag, usr),
		fmt.Sprintf(`INSERT INTO agent_task_queue (
				agent_id, chat_session_id, status, completed_at, chat_compaction_epoch, context_tokens, context_window
			)
			SELECT '%s'::uuid, s.id,
			       CASE WHEN t = 1 THEN 'failed' ELSE 'completed' END,
			       now() - ((t * 5) || ' minutes')::interval,
			       CASE WHEN t <= 4 THEN s.epoch ELSE GREATEST(s.epoch - 1, 0) END,
			       1000 + t, 200000
			FROM c46_sessions s, generate_series(1, 15) t
			WHERE s.g <= 1195`, ag),
	}
	for _, stmt := range seed {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed chat fixture: %v\n%s", err, stmt)
		}
	}

	// Specific behavioral edge cases in the 100-session batch (g in 1..96 plus 1196..1199):
	// - g=1196 (epoch=1): only old-epoch=0 completed run -> must return 0 rows.
	// - g=1197 (epoch=0): NULL chat_compaction_epoch treated as 0 -> must match.
	// - g=1198 (epoch=2): latest completed run has NULL context_tokens/window after older non-NULL -> must return NULLs.
	// - g=1199 (epoch=1): two completed runs with identical completed_at -> tie-break by id DESC.
	var sOldOnly, sNullEpoch, sNullLatest, sTie string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM c46_sessions WHERE g = 1196`).Scan(&sOldOnly); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT id::text FROM c46_sessions WHERE g = 1197`).Scan(&sNullEpoch); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT id::text FROM c46_sessions WHERE g = 1198`).Scan(&sNullLatest); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT id::text FROM c46_sessions WHERE g = 1199`).Scan(&sTie); err != nil {
		t.Fatal(err)
	}
	edgeStmts := []string{
		fmt.Sprintf(`UPDATE chat_session SET compaction_epoch = 1 WHERE id = '%s'::uuid`, sOldOnly),
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, chat_session_id, status, completed_at, chat_compaction_epoch, context_tokens, context_window)
			VALUES ('%s'::uuid, '%s'::uuid, 'completed', now(), 0, 7777, 200000)`, ag, sOldOnly),

		fmt.Sprintf(`UPDATE chat_session SET compaction_epoch = 0 WHERE id = '%s'::uuid`, sNullEpoch),
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, chat_session_id, status, completed_at, chat_compaction_epoch, context_tokens, context_window)
			VALUES ('%s'::uuid, '%s'::uuid, 'completed', now(), NULL, 4242, 128000)`, ag, sNullEpoch),

		fmt.Sprintf(`UPDATE chat_session SET compaction_epoch = 2 WHERE id = '%s'::uuid`, sNullLatest),
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, chat_session_id, status, completed_at, chat_compaction_epoch, context_tokens, context_window)
			VALUES ('%s'::uuid, '%s'::uuid, 'completed', now() - interval '2 minutes', 2, 5000, 200000),
			       ('%s'::uuid, '%s'::uuid, 'completed', now() - interval '1 minute', 2, NULL, NULL)`, ag, sNullLatest, ag, sNullLatest),

		fmt.Sprintf(`UPDATE chat_session SET compaction_epoch = 1 WHERE id = '%s'::uuid`, sTie),
		fmt.Sprintf(`INSERT INTO agent_task_queue (id, agent_id, chat_session_id, status, completed_at, chat_compaction_epoch, context_tokens, context_window)
			VALUES ('00000000-0000-0000-0000-000000000001'::uuid, '%s'::uuid, '%s'::uuid, 'completed', '2026-12-10T00:00:00Z', 1, 1111, 100000),
			       ('ffffffff-ffff-ffff-ffff-ffffffffffff'::uuid, '%s'::uuid, '%s'::uuid, 'completed', '2026-12-10T00:00:00Z', 1, 9999, 200000)`, ag, sTie, ag, sTie),
	}
	for _, stmt := range edgeStmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed chat edge case: %v\n%s", err, stmt)
		}
	}

	for _, tbl := range []string{"chat_session", "agent_task_queue"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	var batchIDs []pgtype.UUID
	rows, err := tx.Query(ctx, `SELECT id FROM c46_sessions WHERE g <= 96 OR g BETWEEN 1196 AND 1199 ORDER BY g`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id pgtype.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		batchIDs = append(batchIDs, id)
	}
	rows.Close()
	// Include a duplicate ID and an unknown UUID to verify deduplication and missing-row safety.
	batchIDs = append(batchIDs, batchIDs[0], pgtype.UUID{Bytes: [16]byte{0xde, 0xad, 0xbe, 0xef}, Valid: true})

	spy := &sqlSpy{DBTX: tx}
	got, err := New(spy).ListLatestRunContextForChatSessions(ctx, batchIDs)
	if err != nil {
		t.Fatal(err)
	}

	legacyRows, err := tx.Query(ctx, legacyListLatestRunContextForChatSessionsSQL, batchIDs)
	if err != nil {
		t.Fatal(err)
	}
	var want []ListLatestRunContextForChatSessionsRow
	for legacyRows.Next() {
		var r ListLatestRunContextForChatSessionsRow
		if err := legacyRows.Scan(&r.ChatSessionID, &r.ContextTokens, &r.ContextWindow); err != nil {
			legacyRows.Close()
			t.Fatal(err)
		}
		want = append(want, r)
	}
	legacyRows.Close()

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LATERAL query diverged from legacy DISTINCT ON: got %d rows, want %d rows", len(got), len(want))
	}
	if len(got) != 99 {
		t.Fatalf("got %d rows, want 99 (96 + 3 matching edge cases, excluding old-epoch-only and unknown)", len(got))
	}
	byID := make(map[string]ListLatestRunContextForChatSessionsRow, len(got))
	for _, r := range got {
		byID[formatUUIDBytes(r.ChatSessionID)] = r
	}
	if _, ok := byID[sOldOnly]; ok {
		t.Fatalf("old-epoch-only session %s unexpectedly returned", sOldOnly)
	}
	if r, ok := byID[sNullEpoch]; !ok || !r.ContextTokens.Valid || r.ContextTokens.Int64 != 4242 {
		t.Fatalf("NULL-epoch session = %+v, want tokens=4242", r)
	}
	if r, ok := byID[sNullLatest]; !ok || r.ContextTokens.Valid || r.ContextWindow.Valid {
		t.Fatalf("NULL-latest session = %+v, want NULL tokens/window", r)
	}
	if r, ok := byID[sTie]; !ok || !r.ContextTokens.Valid || r.ContextTokens.Int64 != 9999 {
		t.Fatalf("tie-break session = %+v, want tokens=9999 from max id", r)
	}

	for _, mode := range []string{"auto", "force_generic_plan"} {
		stats, raw, err := runExplainPreparedWithMode(ctx, tx, mode, "che12146_chat_"+mode, spy.sql, spy.args...)
		if err != nil {
			t.Fatalf("explain mode %s: %v", mode, err)
		}
		atqRows := stats.relationRows["agent_task_queue"]
		t.Logf("ListLatestRunContextForChatSessions (%s): atqRows=%.0f totalRowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
			mode, atqRows, stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)
		if mode == "force_generic_plan" && !strings.Contains(string(raw), "$1") {
			t.Fatalf("force_generic_plan did not produce generic parameterized plan:\n%s", raw)
		}
		if !containsString(stats.indexes, "idx_agent_task_queue_chat_completed_epoch_latest") {
			t.Fatalf("%s: expected idx_agent_task_queue_chat_completed_epoch_latest in %v\n%s", mode, stats.indexes, raw)
		}
		if containsString(stats.seqScans, "agent_task_queue") {
			t.Fatalf("%s: unexpected Seq Scan on agent_task_queue:\n%s", mode, raw)
		}
		if atqRows > 120 {
			t.Fatalf("%s: agent_task_queue examined %.0f rows (want <= 120: 1 probe per session)\n%s", mode, atqRows, raw)
		}
		if stats.buffers > 600 {
			t.Fatalf("%s: touched %d buffers (want <= 600)\n%s", mode, stats.buffers, raw)
		}
		if stats.totalCost >= jitLimit {
			t.Fatalf("%s: totalCost %.1f >= jit_above_cost %.1f", mode, stats.totalCost, jitLimit)
		}
		if stats.executionMs >= 100 {
			t.Fatalf("%s: execution %.2f ms >= 100 ms", mode, stats.executionMs)
		}
	}

	// Negative control: legacy query on the same 100-session batch scans >1,000 agent_task_queue rows.
	legacyStats, _, err := runExplainPreparedWithMode(ctx, tx, "auto", "che12146_chat_legacy", legacyListLatestRunContextForChatSessionsSQL, batchIDs)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("legacy ListLatestRunContextForChatSessions control: atqRows=%.0f totalRowsExamined=%.0f buffers=%d execMs=%.2f",
		legacyStats.relationRows["agent_task_queue"], legacyStats.rowsExamined, legacyStats.buffers, legacyStats.executionMs)
	if legacyStats.relationRows["agent_task_queue"] <= 1000 {
		t.Fatalf("legacy control examined %.0f agent_task_queue rows, expected > 1000 to separate LATERAL index probe from historical scan",
			legacyStats.relationRows["agent_task_queue"])
	}
}

func TestCHE12146ListDecisionDeliveryRequestsOracleAndGenericPlan(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	var ws, otherWS, ag, usr, iss, otherIss, cs string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('che12146-dec', 'che12146-dec', 'D46') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('che12146-other', 'che12146-other', 'D47') RETURNING id::text`).Scan(&otherWS); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode) VALUES ($1::uuid, 'd46-agent', 'local') RETURNING id::text`, ws).Scan(&ag); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('d46-user', 'd46@example.com') RETURNING id::text`).Scan(&usr); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO issue (workspace_id, title, creator_type, creator_id, number) VALUES ($1::uuid, 'd46-iss', 'agent', $2::uuid, 1) RETURNING id::text`, ws, ag).Scan(&iss); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO issue (workspace_id, title, creator_type, creator_id, number) VALUES ($1::uuid, 'd47-iss', 'agent', $2::uuid, 1) RETURNING id::text`, otherWS, ag).Scan(&otherIss); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO chat_session (workspace_id, agent_id, creator_id) VALUES ($1::uuid, $2::uuid, $3::uuid) RETURNING id::text`, ws, ag, usr).Scan(&cs); err != nil {
		t.Fatal(err)
	}

	// Seed 7,500 decision_request rows in one workspace across 2,500 intents, matching C00's cardinality.
	seed := []string{
		fmt.Sprintf(`CREATE TEMP TABLE d46_intents ON COMMIT DROP AS
			SELECT gen_random_uuid() AS id, g FROM generate_series(1, 2500) g`),
		fmt.Sprintf(`INSERT INTO decision_intent (id, workspace_id, issue_id, task_id, agent_id, comment_id, expires_at)
			SELECT id, '%s'::uuid, '%s'::uuid, gen_random_uuid(), '%s'::uuid, gen_random_uuid(), now() + interval '1 day'
			FROM d46_intents`, ws, iss, ag),
		fmt.Sprintf(`INSERT INTO decision_request (
				workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id,
				escalation_class, status, origin, authority, kind, decision_intent_id
			)
			SELECT '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid,
			       'reversible',
			       CASE WHEN g %% 3 = 0 THEN 'cancelled' ELSE 'answered' END,
			       'asked', 'human', 'decision',
			       CASE WHEN g <= 5000 THEN (SELECT id FROM d46_intents WHERE g = 1 + (gs.g %% 2500)) ELSE NULL END
			FROM generate_series(1, 7500) gs(g)`, ws, iss, ag, usr, cs),
	}
	for _, stmt := range seed {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed decision fixture: %v\n%s", err, stmt)
		}
	}

	// Specific semantic edge cases on a dedicated intent:
	// - one answered human request, one cancelled human request (MUST be included),
	// - one authority='agents' request on same intent (MUST be excluded),
	// - one standalone human request in the same workspace (for single-request + overlap checks).
	const (
		standaloneReqID = "10000000-0000-0000-0000-000000000001"
		groupAnsReqID   = "10000000-0000-0000-0000-000000000002"
		groupCanReqID   = "10000000-0000-0000-0000-000000000003"
		groupAgentReqID = "10000000-0000-0000-0000-000000000004"
		otherWsReqID    = "10000000-0000-0000-0000-000000000005"
	)
	var targetIntentID string
	if err := tx.QueryRow(ctx, `INSERT INTO decision_intent (workspace_id, issue_id, task_id, agent_id, comment_id, expires_at)
		VALUES ($1::uuid, $2::uuid, gen_random_uuid(), $3::uuid, gen_random_uuid(), now() + interval '1 day')
		RETURNING id::text`, ws, iss, ag).Scan(&targetIntentID); err != nil {
		t.Fatal(err)
	}
	edgeStmts := []string{
		fmt.Sprintf(`INSERT INTO decision_request (id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, escalation_class, status, origin, authority, kind, decision_intent_id)
			VALUES ('%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, 'reversible', 'answered', 'asked', 'human', 'decision', NULL)`,
			standaloneReqID, ws, iss, ag, usr, cs),
		fmt.Sprintf(`INSERT INTO decision_request (id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, escalation_class, status, origin, authority, kind, decision_intent_id)
			VALUES ('%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, 'reversible', 'answered', 'asked', 'human', 'decision', '%s'::uuid)`,
			groupAnsReqID, ws, iss, ag, usr, cs, targetIntentID),
		fmt.Sprintf(`INSERT INTO decision_request (id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, escalation_class, status, origin, authority, kind, decision_intent_id)
			VALUES ('%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, 'reversible', 'cancelled', 'asked', 'human', 'decision', '%s'::uuid)`,
			groupCanReqID, ws, iss, ag, usr, cs, targetIntentID),
		fmt.Sprintf(`INSERT INTO decision_request (id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, escalation_class, status, origin, authority, kind, decision_intent_id)
			VALUES ('%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, NULL, NULL, 'reversible', 'answered', 'asked', 'agents', 'decision', '%s'::uuid)`,
			groupAgentReqID, ws, iss, ag, targetIntentID),
		fmt.Sprintf(`INSERT INTO decision_request (id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, escalation_class, status, origin, authority, kind, decision_intent_id)
			VALUES ('%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, '%s'::uuid, 'reversible', 'answered', 'asked', 'human', 'decision', NULL)`,
			otherWsReqID, otherWS, otherIss, ag, usr, cs),
	}
	for _, stmt := range edgeStmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed decision edge: %v\n%s", err, stmt)
		}
	}
	if _, err := tx.Exec(ctx, "ANALYZE decision_request"); err != nil {
		t.Fatal(err)
	}

	wsUUID := mustParseUUIDForTest(t, ws)
	intentUUID := mustParseUUIDForTest(t, targetIntentID)
	standaloneUUID := mustParseUUIDForTest(t, standaloneReqID)
	otherWsReqUUID := mustParseUUIDForTest(t, otherWsReqID)

	spy := &sqlSpy{DBTX: tx}
	q := New(spy)

	singleRows, err := q.ListDecisionDeliveryRequests(ctx, ListDecisionDeliveryRequestsParams{
		WorkspaceID: wsUUID,
		RequestID:   standaloneUUID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotIDs := decisionRequestIDs(singleRows); !reflect.DeepEqual(gotIDs, []string{standaloneReqID}) {
		t.Fatalf("single lookup = %v, want [%s]", gotIDs, standaloneReqID)
	}

	groupRows, err := q.ListDecisionDeliveryRequests(ctx, ListDecisionDeliveryRequestsParams{
		WorkspaceID: wsUUID,
		IntentID:    intentUUID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotIDs := decisionRequestIDs(groupRows); !reflect.DeepEqual(gotIDs, []string{groupAnsReqID, groupCanReqID}) {
		t.Fatalf("intent group lookup = %v, want [%s %s] (cancelled included, agents excluded)", gotIDs, groupAnsReqID, groupCanReqID)
	}

	bothRows, err := q.ListDecisionDeliveryRequests(ctx, ListDecisionDeliveryRequestsParams{
		WorkspaceID: wsUUID,
		IntentID:    intentUUID,
		RequestID:   standaloneUUID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotIDs := decisionRequestIDs(bothRows); !reflect.DeepEqual(gotIDs, []string{standaloneReqID, groupAnsReqID, groupCanReqID}) {
		t.Fatalf("combined lookup = %v, want ordered [%s %s %s]", gotIDs, standaloneReqID, groupAnsReqID, groupCanReqID)
	}

	crossWsRows, err := q.ListDecisionDeliveryRequests(ctx, ListDecisionDeliveryRequestsParams{
		WorkspaceID: wsUUID,
		RequestID:   otherWsReqUUID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(crossWsRows) != 0 {
		t.Fatalf("cross-workspace lookup returned %d rows, want 0", len(crossWsRows))
	}

	cases := []struct {
		name   string
		intent pgtype.UUID
		req    pgtype.UUID
	}{
		{name: "request_id_only", req: standaloneUUID},
		{name: "intent_id_only", intent: intentUUID},
	}
	for _, tc := range cases {
		for _, mode := range []string{"auto", "force_generic_plan"} {
			stmtName := "che12146_dec_" + tc.name + "_" + mode
			stats, raw, err := runExplainPreparedWithMode(ctx, tx, mode, stmtName, spy.sql, wsUUID, tc.intent, tc.req)
			if err != nil {
				t.Fatalf("%s/%s: %v", tc.name, mode, err)
			}
			t.Logf("ListDecisionDeliveryRequests (%s/%s): rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
				tc.name, mode, stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)
			if mode == "force_generic_plan" && !strings.Contains(string(raw), "$2") {
				t.Fatalf("%s/%s: force_generic_plan did not produce generic parameterized plan:\n%s", tc.name, mode, raw)
			}
			if containsString(stats.seqScans, "decision_request") {
				t.Fatalf("%s/%s: unexpected Seq Scan on decision_request:\n%s", tc.name, mode, raw)
			}
			if mode == "force_generic_plan" && !containsString(stats.indexes, "idx_decision_request_human_intent") {
				t.Fatalf("%s/%s: expected idx_decision_request_human_intent in %v\n%s", tc.name, mode, stats.indexes, raw)
			}
			if stats.rowsExamined > 20 {
				t.Fatalf("%s/%s: examined %.0f rows (want <= 20)\n%s", tc.name, mode, stats.rowsExamined, raw)
			}
			if stats.buffers > 20 {
				t.Fatalf("%s/%s: touched %d buffers (want <= 20)\n%s", tc.name, mode, stats.buffers, raw)
			}
			if stats.totalCost >= jitLimit {
				t.Fatalf("%s/%s: totalCost %.1f >= jit_above_cost %.1f", tc.name, mode, stats.totalCost, jitLimit)
			}
			if stats.executionMs >= 50 {
				t.Fatalf("%s/%s: execution %.2f ms >= 50 ms", tc.name, mode, stats.executionMs)
			}
		}
	}

	// Negative control: dropping idx_decision_request_human_intent reproduces the C00
	// force_generic_plan Seq Scan over all 7,500+ rows.
	if _, err := tx.Exec(ctx, `DROP INDEX idx_decision_request_human_intent`); err != nil {
		t.Fatal(err)
	}
	ctrlStats, _, err := runExplainPreparedWithMode(ctx, tx, "force_generic_plan", "che12146_dec_ctrl", spy.sql, wsUUID, pgtype.UUID{}, standaloneUUID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListDecisionDeliveryRequests negative control (no human_intent idx, force_generic_plan): rowsExamined=%.0f buffers=%d seqScans=%v",
		ctrlStats.rowsExamined, ctrlStats.buffers, ctrlStats.seqScans)
	if !containsString(ctrlStats.seqScans, "decision_request") || ctrlStats.rowsExamined < 7000 {
		t.Fatalf("negative control did not reproduce Seq Scan: seqScans=%v rows=%.0f", ctrlStats.seqScans, ctrlStats.rowsExamined)
	}
}

func decisionRequestIDs(rows []DecisionRequest) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = formatUUIDBytes(r.ID)
	}
	return out
}

func mustParseUUIDForTest(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	var u pgtype.UUID
	if err := u.Scan(s); err != nil {
		t.Fatalf("parse uuid %q: %v", s, err)
	}
	return u
}
