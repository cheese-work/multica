package db

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type detailedExplainStats struct {
	rowsExamined float64
	buffers      int64
	totalCost    float64
	executionMs  float64
	seqScans     []string
	indexes      []string
}

func runDetailedExplain(ctx context.Context, tx pgx.Tx, query string, args ...any) (detailedExplainStats, []byte, error) {
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		return detailedExplainStats{}, nil, err
	}
	var plans []struct {
		Plan          map[string]any `json:"Plan"`
		ExecutionTime float64        `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		return detailedExplainStats{}, raw, fmt.Errorf("parse explain json: %w: %s", err, raw)
	}
	var st detailedExplainStats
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
		st.rowsExamined += (num(node, "Actual Rows") +
			num(node, "Rows Removed by Filter") +
			num(node, "Rows Removed by Index Recheck") +
			num(node, "Rows Removed by Join Filter")) * loops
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

func currentJITAboveCost(ctx context.Context, t *testing.T, tx pgx.Tx) float64 {
	t.Helper()
	var setting string
	if err := tx.QueryRow(ctx, "SELECT current_setting('jit_above_cost')").Scan(&setting); err != nil {
		t.Fatal(err)
	}
	v, err := strconv.ParseFloat(setting, 64)
	if err != nil || v <= 0 {
		return 100000
	}
	return v
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// extractInstalledRollupCTE pulls the live WITH ... SELECT statement directly
// out of pg_get_functiondef('rollup_task_usage_hourly_window') so EXPLAIN
// inspects the installed migration function's inner plan rather than a copy.
func extractInstalledRollupCTE(ctx context.Context, t *testing.T, tx pgx.Tx) string {
	t.Helper()
	var def string
	if err := tx.QueryRow(ctx, "SELECT pg_get_functiondef('rollup_task_usage_hourly_window(timestamptz,timestamptz)'::regprocedure)").Scan(&def); err != nil {
		t.Fatal(err)
	}
	start := strings.Index(def, "WITH")
	end := strings.Index(def, "INTO v_rows;")
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("unexpected rollup_task_usage_hourly_window body:\n%s", def)
	}
	stmt := def[start:end]
	stmt = strings.ReplaceAll(stmt, "p_from", "$1::timestamptz")
	stmt = strings.ReplaceAll(stmt, "p_to", "$2::timestamptz")
	return stmt
}

func TestCHE11966HourlyUsageRollupWindowBounded(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	const (
		agents            = 6
		histTasksPerAgent = 2000 // 12,000 historical tasks + issues + usage rows
		targetBucketStr   = "2026-12-09T00:00:00Z"
		windowFromStr     = "2026-12-09T00:50:00Z"
		windowToStr       = "2026-12-09T00:55:00Z"
	)
	targetBucket, _ := time.Parse(time.RFC3339, targetBucketStr)
	windowFrom, _ := time.Parse(time.RFC3339, windowFromStr)
	windowTo, _ := time.Parse(time.RFC3339, windowToStr)

	const squadA = "00000000-0000-0000-0000-00000000000a"
	var ws, rt, projA, projB string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('rollup-scale', 'rollup-scale-11966', 'RS6') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider, status) VALUES ($1::uuid, 'rt-rollup', 'local', 'claude', 'online') RETURNING id::text`, ws).Scan(&rt); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO project (workspace_id, title) VALUES ($1::uuid, 'proj-a') RETURNING id::text`, ws).Scan(&projA); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO project (workspace_id, title) VALUES ($1::uuid, 'proj-b') RETURNING id::text`, ws).Scan(&projB); err != nil {
		t.Fatal(err)
	}
	seed := []string{
		fmt.Sprintf(`CREATE TEMP TABLE scale_rollup_agents ON COMMIT DROP AS
			SELECT gen_random_uuid() AS id, g AS ord FROM generate_series(1, %d) g`, agents),
		fmt.Sprintf(`INSERT INTO agent (id, workspace_id, runtime_id, name, runtime_mode)
			SELECT id, '%s'::uuid, '%s'::uuid, 'rollup-agent-' || ord, 'local' FROM scale_rollup_agents`, ws, rt),
		fmt.Sprintf(`CREATE TEMP TABLE scale_rollup_hist ON COMMIT DROP AS
			SELECT gen_random_uuid() AS task_id,
			       gen_random_uuid() AS issue_id,
			       a.id AS agent_id,
			       a.ord AS agent_ord,
			       g AS seq
			FROM scale_rollup_agents a, generate_series(1, %d) g`, histTasksPerAgent),
		fmt.Sprintf(`INSERT INTO issue (id, workspace_id, project_id, number, title, status, creator_type, creator_id)
			SELECT issue_id, '%s'::uuid,
			       CASE WHEN seq %% 3 = 0 THEN NULL WHEN seq %% 3 = 1 THEN '%s'::uuid ELSE '%s'::uuid END,
			       (agent_ord - 1) * %d + seq,
			       'hist issue ' || seq, 'done', 'agent', agent_id
			FROM scale_rollup_hist`, ws, projA, projB, histTasksPerAgent),
		fmt.Sprintf(`INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, created_at, completed_at)
			SELECT task_id, agent_id, '%s'::uuid, issue_id, 'completed',
			       '%s'::timestamptz - ((10 + (seq %% 720)) || ' hours')::interval,
			       '%s'::timestamptz - ((10 + (seq %% 720)) || ' hours')::interval
			FROM scale_rollup_hist`, rt, targetBucketStr, targetBucketStr),
		fmt.Sprintf(`INSERT INTO task_usage (task_id, provider, model, input_tokens, output_tokens, created_at, updated_at)
			SELECT task_id, 'claude',
			       CASE WHEN seq %% 2 = 0 THEN 'claude-sonnet-4-6' ELSE 'claude-opus-4-7' END,
			       100, 25,
			       '%s'::timestamptz - ((10 + (seq %% 720)) || ' hours')::interval + interval '15 minutes',
			       '%s'::timestamptz - ((10 + (seq %% 720)) || ' hours')::interval + interval '20 minutes'
			FROM scale_rollup_hist`, targetBucketStr, targetBucketStr),
		// Target dirty hour: 6 agents x 2 runs (one standalone, one squad; one earlier in hour, one updated in [00:50, 00:55)).
		fmt.Sprintf(`CREATE TEMP TABLE scale_rollup_hot ON COMMIT DROP AS
			SELECT gen_random_uuid() AS task_id,
			       gen_random_uuid() AS issue_id,
			       a.id AS agent_id,
			       a.ord AS agent_ord,
			       r AS run_idx
			FROM scale_rollup_agents a, generate_series(1, 2) r`),
		fmt.Sprintf(`INSERT INTO issue (id, workspace_id, project_id, number, title, status, creator_type, creator_id)
			SELECT issue_id, '%s'::uuid, '%s'::uuid, 500000 + agent_ord * 10 + run_idx,
			       'hot issue', 'in_progress', 'agent', agent_id
			FROM scale_rollup_hot`, ws, projA),
		fmt.Sprintf(`INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, squad_id, status, created_at, completed_at)
			SELECT task_id, agent_id, '%s'::uuid, issue_id,
			       CASE WHEN run_idx = 2 THEN '%s'::uuid ELSE NULL END,
			       'completed', '%s'::timestamptz + interval '10 minutes', '%s'::timestamptz + interval '12 minutes'
			FROM scale_rollup_hot`, rt, squadA, targetBucketStr, targetBucketStr),
		fmt.Sprintf(`INSERT INTO task_usage (
				task_id, provider, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
				cache_write_1h_tokens, cost_usd_ticks, cost_usd_est_ticks, cost_basis, created_at, updated_at
			)
			SELECT task_id, 'claude', 'claude-sonnet-4-6',
			       1000 * run_idx, 200 * run_idx, 50, 10, 5,
			       CASE WHEN run_idx = 1 THEN 500000 ELSE NULL END,
			       CASE WHEN run_idx = 2 THEN 900000 ELSE NULL END,
			       CASE WHEN run_idx = 1 THEN 'reconciled' ELSE 'incomplete' END,
			       '%s'::timestamptz + (run_idx * 12 || ' minutes')::interval,
			       CASE WHEN run_idx = 2 THEN '%s'::timestamptz + interval '1 minute' ELSE '%s'::timestamptz + interval '15 minutes' END
			FROM scale_rollup_hot`, targetBucketStr, windowFromStr, targetBucketStr),
	}
	for _, stmt := range seed {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed rollup fixture: %v\n%s", err, stmt)
		}
	}
	// Seed one stale hourly row + dirty queue entry whose raw rows are absent so deleted_empty exercises too.
	var firstAgent string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM scale_rollup_agents WHERE ord = 1`).Scan(&firstAgent); err != nil {
		t.Fatal(err)
	}
	staleBucket := targetBucket.Add(-2 * time.Hour)
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_usage_hourly (
			bucket_hour, workspace_id, runtime_id, agent_id, project_id, squad_id,
			provider, model, input_tokens, task_count, event_count
		) VALUES ($1, $2::uuid, $3::uuid, $4::uuid, NULL, NULL, 'openai', 'gpt-5', 999, 1, 1)`,
		staleBucket, ws, rt, firstAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_usage_hourly_dirty (
			bucket_hour, workspace_id, runtime_id, agent_id, project_id, squad_id, provider, model, enqueued_at
		) VALUES ($1, $2::uuid, $3::uuid, $4::uuid, NULL, NULL, 'openai', 'gpt-5', $5)`,
		staleBucket, ws, rt, firstAgent, windowFrom.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}

	for _, tbl := range []string{"agent", "issue", "agent_task_queue", "task_usage", "task_usage_hourly", "task_usage_hourly_dirty"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	cteSQL := extractInstalledRollupCTE(ctx, t, tx)
	if _, err := tx.Exec(ctx, "SAVEPOINT sp_explain_rollup"); err != nil {
		t.Fatal(err)
	}
	stats, raw, err := runDetailedExplain(ctx, tx, cteSQL, windowFrom, windowTo)
	if err != nil {
		t.Fatalf("explain rollup CTE: %v", err)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_explain_rollup"); err != nil {
		t.Fatal(err)
	}
	t.Logf("rollup CTE stats: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f indexes=%v",
		stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.indexes)

	if !containsString(stats.indexes, "idx_task_usage_hour_bucket_provider_model") {
		t.Fatalf("expected idx_task_usage_hour_bucket_provider_model in rollup plan, got %v;\n%s", stats.indexes, raw)
	}
	if stats.rowsExamined > 600 {
		t.Fatalf("rollup CTE examined %.0f rows (want <= 600); plan:\n%s", stats.rowsExamined, raw)
	}
	if stats.buffers > 600 {
		t.Fatalf("rollup CTE touched %d buffers (want <= 600); plan:\n%s", stats.buffers, raw)
	}
	if stats.totalCost >= jitLimit {
		t.Fatalf("rollup CTE totalCost %.1f >= jit_above_cost %.1f", stats.totalCost, jitLimit)
	}
	if stats.executionMs >= 100 {
		t.Fatalf("rollup CTE execution %.2f ms >= 100 ms", stats.executionMs)
	}

	var touched int64
	if err := tx.QueryRow(ctx, `SELECT rollup_task_usage_hourly_window($1, $2)`, windowFrom, windowTo).Scan(&touched); err != nil {
		t.Fatal(err)
	}
	// 6 agents x 2 squad buckets (NULL + squadA) upserted + 1 stale bucket deleted = 13 rows.
	if touched != 13 {
		t.Fatalf("rollup_task_usage_hourly_window touched = %d, want 13", touched)
	}
	var bucketRows, sumIn, sumOut, sumAuth, sumUncostedIn, sumEst, sumIncomplete int64
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		       COALESCE(SUM(cost_usd_ticks),0), COALESCE(SUM(uncosted_input_tokens),0),
		       COALESCE(SUM(cost_usd_est_ticks),0), COALESCE(SUM(incomplete_event_count),0)
		FROM task_usage_hourly
		WHERE workspace_id = $1::uuid AND bucket_hour = $2`, ws, targetBucket).
		Scan(&bucketRows, &sumIn, &sumOut, &sumAuth, &sumUncostedIn, &sumEst, &sumIncomplete); err != nil {
		t.Fatal(err)
	}
	if bucketRows != 12 || sumIn != 6*3000 || sumOut != 6*600 || sumAuth != 6*500000 || sumUncostedIn != 6*2000 || sumEst != 6*900000 || sumIncomplete != 6 {
		t.Fatalf("unexpected hourly totals: rows=%d in=%d out=%d auth=%d uncostIn=%d est=%d inc=%d",
			bucketRows, sumIn, sumOut, sumAuth, sumUncostedIn, sumEst, sumIncomplete)
	}
	var staleRemaining int64
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM task_usage_hourly WHERE workspace_id = $1::uuid AND bucket_hour = $2`, ws, staleBucket).Scan(&staleRemaining); err != nil {
		t.Fatal(err)
	}
	if staleRemaining != 0 {
		t.Fatalf("stale empty bucket was not deleted: %d rows remain", staleRemaining)
	}
}

func TestCHE11966ReleaseStopsAttestedByDaemonBounded(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	var ws, rt, otherRt, ag, otherAg, iss1, iss2 string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('stop-scale', 'stop-scale-11966', 'SS6') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider, status) VALUES ($1::uuid, 'rt-stop-1', 'local', 'claude', 'online') RETURNING id::text`, ws).Scan(&rt); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider, status) VALUES ($1::uuid, 'rt-stop-2', 'local', 'codex', 'online') RETURNING id::text`, ws).Scan(&otherRt); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, runtime_id, name, runtime_mode) VALUES ($1::uuid, $2::uuid, 'ag-stop-1', 'local') RETURNING id::text`, ws, rt).Scan(&ag); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, runtime_id, name, runtime_mode) VALUES ($1::uuid, $2::uuid, 'ag-stop-2', 'local') RETURNING id::text`, ws, otherRt).Scan(&otherAg); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO issue (workspace_id, number, title, status, creator_type, creator_id) VALUES ($1::uuid, 1, 'stop-1', 'in_progress', 'agent', $2::uuid) RETURNING id::text`, ws, ag).Scan(&iss1); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO issue (workspace_id, number, title, status, creator_type, creator_id) VALUES ($1::uuid, 2, 'stop-2', 'in_progress', 'agent', $2::uuid) RETURNING id::text`, ws, ag).Scan(&iss2); err != nil {
		t.Fatal(err)
	}

	// 12,000 completed tasks on target runtime + 3,040 cancelled tasks (acked, other runtime, stop_unconfirmed, or cleanup_pending).
	seed := []string{
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, runtime_id, status, dispatched_at, completed_at)
			SELECT '%s'::uuid, '%s'::uuid, 'completed', now() - interval '1 day', now() - interval '23 hours'
			FROM generate_series(1, 12000)`, ag, rt),
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, runtime_id, status, failure_reason, dispatched_at, cancel_acked_at)
			SELECT '%s'::uuid, '%s'::uuid, 'cancelled', 'superseded_head', now() - interval '2 hours', now() - interval '1 hour'
			FROM generate_series(1, 2000)`, ag, rt),
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, runtime_id, status, failure_reason, dispatched_at)
			SELECT '%s'::uuid, '%s'::uuid, 'cancelled', 'user_cancelled', now() - interval '2 hours'
			FROM generate_series(1, 540)`, ag, rt),
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, runtime_id, status, failure_reason, dispatched_at)
			SELECT '%s'::uuid, '%s'::uuid, 'cancelled', 'superseded_head', now() - interval '2 hours'
			FROM generate_series(1, 500)`, otherAg, otherRt),
	}
	for _, stmt := range seed {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed stop tasks: %v", err)
		}
	}

	var releaseReconcile, releaseHostScan, heldLive, heldCleanup string
	if err := tx.QueryRow(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, failure_reason, dispatched_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'cancelled', 'superseded_head', now() - interval '10 minutes') RETURNING id::text`, ag, rt, iss1).Scan(&releaseReconcile); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, failure_reason, dispatched_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'cancelled', 'pr_merged', now() - interval '3 hours') RETURNING id::text`, ag, rt, iss2).Scan(&releaseHostScan); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, failure_reason, dispatched_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'cancelled', 'pr_closed', now() - interval '10 minutes') RETURNING id::text`, ag, rt, iss1).Scan(&heldLive); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, failure_reason, dispatched_at, result)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'cancelled', 'superseded_head', now() - interval '10 minutes', '{"process_cleanup_pending":"true"}'::jsonb) RETURNING id::text`, ag, rt, iss1).Scan(&heldCleanup); err != nil {
		t.Fatal(err)
	}

	for _, tbl := range []string{"agent_runtime", "agent_task_queue"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	var rtUUID, liveUUID pgtype.UUID
	_ = rtUUID.Scan(rt)
	_ = liveUUID.Scan(heldLive)
	now := time.Now()
	params := ReleaseStopsAttestedByDaemonParams{
		DispatchedAfter:  pgtype.Timestamptz{Time: now.Add(-1 * time.Hour), Valid: true},
		RuntimeID:        rtUUID,
		DispatchedBefore: pgtype.Timestamptz{Time: now.Add(-2 * time.Minute), Valid: true},
		HostScanOk:       true,
		LiveTaskIds:      []pgtype.UUID{liveUUID},
		HostTaskIds:      []pgtype.UUID{},
	}

	if _, err := tx.Exec(ctx, "SAVEPOINT sp_stop_spy"); err != nil {
		t.Fatal(err)
	}
	spy := &sqlSpy{DBTX: tx}
	gotRows, err := New(spy).ReleaseStopsAttestedByDaemon(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_stop_spy"); err != nil {
		t.Fatal(err)
	}

	if _, err := tx.Exec(ctx, "SAVEPOINT sp_stop_explain"); err != nil {
		t.Fatal(err)
	}
	stats, raw, err := runDetailedExplain(ctx, tx, spy.sql, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT sp_stop_explain"); err != nil {
		t.Fatal(err)
	}
	t.Logf("ReleaseStopsAttestedByDaemon stats: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f indexes=%v",
		stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.indexes)

	if !containsString(stats.indexes, "idx_agent_task_queue_unacked_stop_release") {
		t.Fatalf("expected idx_agent_task_queue_unacked_stop_release in plan, got %v\n%s", stats.indexes, raw)
	}
	if stats.rowsExamined > 25 {
		t.Fatalf("ReleaseStopsAttestedByDaemon examined %.0f rows (want <= 25)\n%s", stats.rowsExamined, raw)
	}
	if stats.buffers > 80 {
		t.Fatalf("ReleaseStopsAttestedByDaemon touched %d buffers (want <= 80)\n%s", stats.buffers, raw)
	}
	if stats.totalCost >= jitLimit {
		t.Fatalf("ReleaseStopsAttestedByDaemon totalCost %.1f >= jit_above_cost %.1f", stats.totalCost, jitLimit)
	}
	if stats.executionMs >= 100 {
		t.Fatalf("ReleaseStopsAttestedByDaemon execution %.2f ms >= 100 ms", stats.executionMs)
	}
	if len(gotRows) != 2 {
		t.Fatalf("released %d rows, want 2 (%s and %s); heldCleanup=%s", len(gotRows), releaseReconcile, releaseHostScan, heldCleanup)
	}
}

func TestCHE11966ChecksWatchedPRQueriesBounded(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	var ws, ag string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('checks-watch', 'checks-watch-11966', 'CW6') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode) VALUES ($1::uuid, 'ag-cw', 'local') RETURNING id::text`, ws).Scan(&ag); err != nil {
		t.Fatal(err)
	}

	const installID int64 = 9911966
	const repoName = "multica-watch-scale"
	seed := []string{
		`CREATE TEMP TABLE cw_issues ON COMMIT DROP AS
			SELECT gen_random_uuid() AS issue_id, gen_random_uuid() AS pr_id, g FROM generate_series(1, 8800) g`,
		fmt.Sprintf(`INSERT INTO issue (id, workspace_id, number, title, status, creator_type, creator_id)
			SELECT issue_id, '%s'::uuid, g, 'cw issue ' || g, 'in_progress', 'agent', '%s'::uuid FROM cw_issues`, ws, ag),
		fmt.Sprintf(`INSERT INTO github_pull_request (
				id, workspace_id, installation_id, repo_owner, repo_name, pr_number,
				title, state, html_url, pr_created_at, pr_updated_at,
				head_sha, snapshot_head_sha, snapshot_fetched_at, head_repo_same
			)
			SELECT pr_id, '%s'::uuid, %d, 'acme', '%s', g,
			       'PR ' || g, CASE WHEN g %% 4 = 0 THEN 'draft' ELSE 'open' END,
			       'https://example.invalid/pr/' || g, now(), now(),
			       'sha-' || g,
			       CASE WHEN g IN (2, 4) THEN 'old-sha-' || g ELSE 'sha-' || g END,
			       CASE WHEN g IN (1, 3, 5) THEN now() - interval '10 minutes' ELSE now() END,
			       true
			FROM cw_issues`, ws, installID, repoName),
		`INSERT INTO issue_pull_request (issue_id, pull_request_id, link_kind)
			SELECT issue_id, pr_id, 'reference' FROM cw_issues WHERE g <= 7100`,
		// 3,300 issues x 5 enabled system_rule wakeups = 16,500 enabled wakeups (non-checks_finished).
		fmt.Sprintf(`INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, system_rule)
			SELECT gen_random_uuid(), '%s'::uuid, i.issue_id, 'sys', 'event', 'continuous', true, r
			FROM (SELECT issue_id FROM cw_issues WHERE g <= 3300) i,
			     unnest(ARRAY['pr_needs_attention', 'pr_checks_failed', 'pr_merged', 'pr_checks_passed', 'pr_dequeued']) r`, ws),
		// 9 enabled checks_finished condition wakeups on PRs 1..9 (PRs 1, 2, 3, 4, 5 are stale or head-mismatched; 6..9 are fresh).
		fmt.Sprintf(`INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, condition, next_fire_at)
			SELECT gen_random_uuid(), '%s'::uuid, issue_id, 'watch checks', 'event', 'once', true,
			       '{"type":"pull_request","event":"checks_finished"}'::jsonb, now() + interval '1 hour'
			FROM cw_issues WHERE g <= 9`, ws),
	}
	for _, stmt := range seed {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed checks-watch fixture: %v\n%s", err, stmt)
		}
	}
	for _, tbl := range []string{"workspace", "github_pull_request", "issue_pull_request", "issue_wakeup", "chat_wakeup"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	spy := &sqlSpy{DBTX: tx}
	rows, err := New(spy).ListStaleChecksWatchedGitHubPRs(ctx, ListStaleChecksWatchedGitHubPRsParams{
		OlderThan: pgtype.Timestamptz{Time: time.Now().Add(-2 * time.Minute), Valid: true},
		MaxRows:   50,
	})
	if err != nil {
		t.Fatal(err)
	}
	stats, raw, err := runDetailedExplain(ctx, tx, spy.sql, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListStaleChecksWatchedGitHubPRs stats: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
		stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)

	if !containsString(stats.indexes, "idx_issue_wakeup_pr_checks_finished") {
		t.Fatalf("expected idx_issue_wakeup_pr_checks_finished in plan, got %v\n%s", stats.indexes, raw)
	}
	if containsString(stats.seqScans, "issue_pull_request") || containsString(stats.seqScans, "github_pull_request") || containsString(stats.seqScans, "issue_wakeup") {
		t.Fatalf("unexpected seq scan %v in ListStaleChecksWatchedGitHubPRs:\n%s", stats.seqScans, raw)
	}
	if stats.rowsExamined > 250 {
		t.Fatalf("ListStaleChecksWatchedGitHubPRs examined %.0f rows (want <= 250)\n%s", stats.rowsExamined, raw)
	}
	if stats.buffers > 250 {
		t.Fatalf("ListStaleChecksWatchedGitHubPRs touched %d buffers (want <= 250)\n%s", stats.buffers, raw)
	}
	if stats.totalCost >= jitLimit {
		t.Fatalf("ListStaleChecksWatchedGitHubPRs totalCost %.1f >= jit_above_cost %.1f", stats.totalCost, jitLimit)
	}
	if stats.executionMs >= 100 {
		t.Fatalf("ListStaleChecksWatchedGitHubPRs execution %.2f ms >= 100 ms", stats.executionMs)
	}

	got := map[int32]bool{}
	for _, r := range rows {
		if r.InstallationID == installID && r.RepoName == repoName {
			got[r.PrNumber] = true
		}
	}
	for _, wantPR := range []int32{1, 2, 3, 4, 5} {
		if !got[wantPR] {
			t.Fatalf("missing watched stale PR %d in %v", wantPR, got)
		}
	}
	for _, freshPR := range []int32{6, 7, 8, 9, 10} {
		if got[freshPR] {
			t.Fatalf("unexpected fresh/unwatched PR %d in %v", freshPR, got)
		}
	}

	nums, err := New(spy).ListChecksWatchedGitHubPRNumbers(ctx, ListChecksWatchedGitHubPRNumbersParams{
		InstallationID: installID,
		RepoOwner:      "acme",
		RepoName:       repoName,
		PrNumbers:      []int32{1, 6, 15, 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	numStats, numRaw, err := runDetailedExplain(ctx, tx, spy.sql, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(numStats.indexes, "idx_issue_wakeup_pr_checks_finished") || numStats.rowsExamined > 250 {
		t.Fatalf("ListChecksWatchedGitHubPRNumbers unindexed or wide scan (rows=%.0f indexes=%v):\n%s",
			numStats.rowsExamined, numStats.indexes, numRaw)
	}
	if len(nums) != 2 {
		t.Fatalf("ListChecksWatchedGitHubPRNumbers = %v, want [1 6]", nums)
	}
}

func TestCHE11966ListWeeklyGuardPausedWakeupsBounded(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	var ws, ag, iss string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('weekly-paused', 'weekly-paused-11966', 'WP6') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode) VALUES ($1::uuid, 'ag-wp', 'local') RETURNING id::text`, ws).Scan(&ag); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO issue (workspace_id, number, title, status, creator_type, creator_id) VALUES ($1::uuid, 1, 'wp-issue', 'in_progress', 'agent', $2::uuid) RETURNING id::text`, ws, ag).Scan(&iss); err != nil {
		t.Fatal(err)
	}

	// 47,000 wakeups (30,500 disabled historical + 16,500 enabled system_rule), plus 2 weekly_run_guard paused rows.
	seed := []string{
		fmt.Sprintf(`INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, disabled_at)
			SELECT gen_random_uuid(), '%s'::uuid, '%s'::uuid, repeat('historical wakeup ', 12), 'at', 'once', false, now()
			FROM generate_series(1, 30500)`, ws, iss),
		fmt.Sprintf(`CREATE TEMP TABLE wp_sys_issues ON COMMIT DROP AS SELECT gen_random_uuid() AS id, g FROM generate_series(1, 3300) g`),
		fmt.Sprintf(`INSERT INTO issue (id, workspace_id, number, title, status, creator_type, creator_id)
			SELECT id, '%s'::uuid, 100 + g, 'sys ' || g, 'in_progress', 'agent', '%s'::uuid FROM wp_sys_issues`, ws, ag),
		fmt.Sprintf(`INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, system_rule)
			SELECT gen_random_uuid(), '%s'::uuid, i.id, 'sys', 'event', 'continuous', true, r
			FROM wp_sys_issues i, unnest(ARRAY['pr_needs_attention', 'pr_checks_failed', 'pr_merged', 'pr_checks_passed', 'pr_dequeued']) r`, ws),
		fmt.Sprintf(`INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, paused_reason, updated_at)
			VALUES (gen_random_uuid(), '%s'::uuid, '%s'::uuid, 'paused-1', 'event', 'continuous', false, 'weekly_run_guard', now() - interval '5 minutes'),
			       (gen_random_uuid(), '%s'::uuid, '%s'::uuid, 'paused-2', 'event', 'continuous', false, 'weekly_run_guard', now() - interval '1 minute')`,
			ws, iss, ws, iss),
	}
	for _, stmt := range seed {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed weekly paused fixture: %v", err)
		}
	}
	if _, err := tx.Exec(ctx, "ANALYZE issue_wakeup"); err != nil {
		t.Fatal(err)
	}

	spy := &sqlSpy{DBTX: tx}
	rows, err := New(spy).ListWeeklyGuardPausedWakeups(ctx, ListWeeklyGuardPausedWakeupsParams{
		PageSize: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	stats, raw, err := runDetailedExplain(ctx, tx, spy.sql, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListWeeklyGuardPausedWakeups stats: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
		stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)

	if !containsString(stats.indexes, "idx_issue_wakeup_paused_reason") {
		t.Fatalf("expected idx_issue_wakeup_paused_reason in plan, got %v\n%s", stats.indexes, raw)
	}
	if containsString(stats.seqScans, "issue_wakeup") {
		t.Fatalf("unexpected Seq Scan on issue_wakeup:\n%s", raw)
	}
	if stats.rowsExamined > 50 {
		t.Fatalf("ListWeeklyGuardPausedWakeups examined %.0f rows (want <= 50)\n%s", stats.rowsExamined, raw)
	}
	if stats.buffers > 80 {
		t.Fatalf("ListWeeklyGuardPausedWakeups touched %d buffers (want <= 80)\n%s", stats.buffers, raw)
	}
	if stats.totalCost >= jitLimit {
		t.Fatalf("ListWeeklyGuardPausedWakeups totalCost %.1f >= jit_above_cost %.1f", stats.totalCost, jitLimit)
	}
	if stats.executionMs >= 100 {
		t.Fatalf("ListWeeklyGuardPausedWakeups execution %.2f ms >= 100 ms", stats.executionMs)
	}
	var matchedInWS int
	for _, r := range rows {
		if fmt.Sprintf("%x-%x-%x-%x-%x", r.WorkspaceID.Bytes[0:4], r.WorkspaceID.Bytes[4:6], r.WorkspaceID.Bytes[6:8], r.WorkspaceID.Bytes[8:10], r.WorkspaceID.Bytes[10:16]) == ws {
			matchedInWS++
		}
	}
	if matchedInWS != 2 {
		t.Fatalf("matched %d paused wakeups in fixture workspace, want 2", matchedInWS)
	}
}

func TestCHE11966ListWaitingStageOwnersBounded(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	var ws, agReview, agDevice, agBrowser, agAuthor string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('stage-scale', 'stage-scale-11966', 'SG6') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		name string
		dst  *string
	}{
		{"ag-review", &agReview},
		{"ag-device", &agDevice},
		{"ag-browser", &agBrowser},
		{"ag-author", &agAuthor},
	} {
		if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode) VALUES ($1::uuid, $2, 'local') RETURNING id::text`, ws, pair.name).Scan(pair.dst); err != nil {
			t.Fatal(err)
		}
	}

	// 6,000 issues; 1,900 historical stage_queue_waiting rows already satisfied by a task >= queued_at
	// (plus 8 author tasks per issue that previously forced 8+ heap fetches via idx_agent_task_queue_issue_id),
	// and 6 genuinely waiting rows across review, device, and browser stages.
	seed := []string{
		`CREATE TEMP TABLE sg_issues ON COMMIT DROP AS SELECT gen_random_uuid() AS id, g FROM generate_series(1, 6000) g`,
		fmt.Sprintf(`INSERT INTO issue (id, workspace_id, number, title, status, creator_type, creator_id)
			SELECT id, '%s'::uuid, g,
			       CASE
			           WHEN g IN (1901, 1902) THEN 'device gate: SG6-' || g
			           WHEN g IN (1903, 1904) THEN 'browser gate: SG6-' || g
			           ELSE 'work item ' || g
			       END,
			       'in_progress', 'agent', '%s'::uuid
			FROM sg_issues`, ws, agAuthor),
		fmt.Sprintf(`INSERT INTO stage_queue_waiting (issue_id, agent_id, queued_at)
			SELECT id, '%s'::uuid, now() - interval '2 hours'
			FROM sg_issues WHERE g <= 1900`, agReview),
		// 8 unrelated author runs per issue + 1 reviewer run after queued_at that settles all 1,900 historical entries.
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, issue_id, status, created_at, completed_at)
			SELECT '%s'::uuid, i.id, 'completed',
			       now() - interval '3 hours' + (k || ' minutes')::interval,
			       now() - interval '3 hours' + (k || ' minutes')::interval
			FROM (SELECT id FROM sg_issues WHERE g <= 1900) i, generate_series(1, 8) k`, agAuthor),
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, issue_id, status, created_at, completed_at)
			SELECT '%s'::uuid, id, 'completed', now() - interval '1 hour', now() - interval '1 hour'
			FROM sg_issues WHERE g <= 1900`, agReview),
		// Genuinely waiting entries (no task for that agent >= queued_at, even though author tasks exist).
		fmt.Sprintf(`INSERT INTO agent_task_queue (agent_id, issue_id, status, created_at, completed_at)
			SELECT '%s'::uuid, id, 'completed', now() - interval '5 minutes', now() - interval '5 minutes'
			FROM sg_issues WHERE g BETWEEN 1901 AND 1906`, agAuthor),
		fmt.Sprintf(`INSERT INTO stage_queue_waiting (issue_id, agent_id, queued_at)
			SELECT id,
			       CASE
			           WHEN g IN (1901, 1902) THEN '%s'::uuid
			           WHEN g IN (1903, 1904) THEN '%s'::uuid
			           ELSE '%s'::uuid
			       END,
			       now() - interval '10 minutes'
			FROM sg_issues WHERE g BETWEEN 1901 AND 1906`, agDevice, agBrowser, agReview),
	}
	for _, stmt := range seed {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed stage waiting fixture: %v", err)
		}
	}
	for _, tbl := range []string{"issue", "stage_queue_waiting", "agent_task_queue"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	spy := &sqlSpy{DBTX: tx}
	owners, err := New(spy).ListWaitingStageOwners(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stats, raw, err := runDetailedExplain(ctx, tx, spy.sql, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListWaitingStageOwners stats: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
		stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)

	if !containsString(stats.indexes, "idx_agent_task_queue_issue_agent_created_at") {
		t.Fatalf("expected idx_agent_task_queue_issue_agent_created_at in plan, got %v\n%s", stats.indexes, raw)
	}
	if containsString(stats.seqScans, "issue") || containsString(stats.seqScans, "agent_task_queue") {
		t.Fatalf("unexpected Seq Scan %v in ListWaitingStageOwners:\n%s", stats.seqScans, raw)
	}
	if stats.rowsExamined > 8500 {
		t.Fatalf("ListWaitingStageOwners examined %.0f rows (want <= 8500)\n%s", stats.rowsExamined, raw)
	}
	if stats.buffers > 8500 {
		t.Fatalf("ListWaitingStageOwners touched %d buffers (want <= 8500)\n%s", stats.buffers, raw)
	}
	if stats.totalCost >= jitLimit {
		t.Fatalf("ListWaitingStageOwners totalCost %.1f >= jit_above_cost %.1f", stats.totalCost, jitLimit)
	}
	if stats.executionMs >= 100 {
		t.Fatalf("ListWaitingStageOwners execution %.2f ms >= 100 ms", stats.executionMs)
	}

	got := map[string]bool{}
	for _, o := range owners {
		id := fmt.Sprintf("%x-%x-%x-%x-%x", o.AgentID.Bytes[0:4], o.AgentID.Bytes[4:6], o.AgentID.Bytes[6:8], o.AgentID.Bytes[8:10], o.AgentID.Bytes[10:16])
		got[o.Stage+":"+id] = true
	}
	for _, want := range []string{"device:" + agDevice, "browser:" + agBrowser, "review:" + agReview} {
		if !got[want] {
			t.Fatalf("missing stage owner %s in %v", want, got)
		}
	}
}
