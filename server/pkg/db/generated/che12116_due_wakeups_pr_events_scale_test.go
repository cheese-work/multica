package db

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// legacyListDueWakeupsCHE12116 is ListDueWakeups before CHE-12116: a UNION of
// candidate ids joined back to issue_wakeup by id. The test runs it beside the
// current query to prove the rewrite returns the same rows for fewer buffers.
const legacyListDueWakeupsCHE12116 = `WITH candidates AS (
 SELECT id FROM issue_wakeup WHERE enabled AND kind<>'event' AND next_fire_at<=now()
 UNION
 SELECT id FROM issue_wakeup WHERE enabled AND expires_at<=now()
 UNION
 SELECT id FROM issue_wakeup WHERE enabled AND condition IS NOT NULL AND next_fire_at<=now()
 UNION
 SELECT w.id FROM issue_wakeup w JOIN issue i ON i.id=w.issue_id AND i.workspace_id=w.workspace_id
 WHERE NOT w.enabled AND w.paused_reason='rate' AND w.system_rule IN ('pr_merged','pr_checks_failed','pr_needs_attention','pr_checks_passed','pr_dequeued')
  AND i.status<>'cancelled'
  AND NOT EXISTS(SELECT 1 FROM issue_status s WHERE s.workspace_id=i.workspace_id AND s.key=i.status AND s.category='closed')
)
SELECT w.* FROM candidates c JOIN issue_wakeup w ON w.id=c.id
WHERE ($1::uuid[] IS NULL OR w.workspace_id = ANY($1::uuid[]))
  AND NOT (w.id = ANY($2::uuid[]))
  AND (w.aggregate_retry_at IS NULL OR w.aggregate_retry_at<=now())
  AND NOT EXISTS(SELECT 1 FROM issue ip JOIN project pp ON pp.id=ip.project_id AND pp.workspace_id=ip.workspace_id WHERE ip.id=w.issue_id AND pp.status IN ('paused','cancelled','completed'))
 AND (NOT EXISTS(SELECT 1 FROM workspace ws WHERE ws.id=w.workspace_id AND ws.settings->>'wakeups_paused'='true')
  OR EXISTS(SELECT 1 FROM issue_wakeup_receipt r WHERE r.wakeup_id=w.id AND r.processed_at IS NULL AND NOT (w.kind='at' AND r.event_type='time.due') AND NOT (w.condition IS NOT NULL AND r.event_type NOT IN ('condition.met','wakeup.timeout','wakeup.manual')))
  OR (w.enabled AND w.kind IN ('every','cron') AND w.next_fire_at<=now()))
ORDER BY (w.kind<>'at'),w.updated_at,w.id LIMIT $3`

// che12116DueSeed is a scheduler-shaped issue_wakeup table: a large disabled
// history with stale next_fire_at, enabled system rules that are never due, a
// due backlog of condition checks (a third of them frozen by a completed
// project), due schedules, expiring rules and rate-paused PR rules. Rows the
// test names carry an instruction starting with want-in or want-out.
const che12116DueSeed = `
CREATE TEMP TABLE c12116_issue ON COMMIT DROP AS SELECT gen_random_uuid() AS id, g FROM generate_series(1, 1500) g;
INSERT INTO project (id, workspace_id, title, status) VALUES (:frozen, :ws, 'frozen', 'completed'), (:active, :ws, 'active', 'in_progress');
INSERT INTO issue (id, workspace_id, number, title, status, creator_type, creator_id, project_id)
SELECT id, :ws, g, 'due ' || g, CASE WHEN g % 10 = 0 THEN 'cancelled' ELSE 'in_progress' END, 'agent', :ag,
       CASE WHEN g % 3 = 0 THEN :frozen ELSE :active END
FROM c12116_issue;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, disabled_at, next_fire_at, updated_at)
SELECT gen_random_uuid(), :ws, i.id, repeat('historical wakeup ', 12), 'at', 'once', false, now() - interval '1 day',
       now() - (s.n || ' minutes')::interval, now() - (s.n || ' minutes')::interval
FROM generate_series(1, 20000) s(n) JOIN c12116_issue i ON i.g = 1 + s.n % 1500;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, condition, next_fire_at, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'condition', 'event', 'once', true, '{"type":"issue_field","field":"status","value":"done"}'::jsonb,
       now() - (s.n || ' seconds')::interval, now() - (s.n || ' seconds')::interval
FROM generate_series(1, 900) s(n) JOIN c12116_issue i ON i.g = 1 + s.n % 1500;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, interval_seconds, next_fire_at, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'schedule', 'every', 'continuous', true, 3600, now() - (s.n || ' seconds')::interval, now() - (s.n || ' minutes')::interval
FROM generate_series(1, 60) s(n) JOIN c12116_issue i ON i.g = 1 + (s.n * 13) % 1500;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, event_types, expires_at, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'expiring', 'event', 'once', true, '{comment.created}',
       CASE WHEN s.n <= 150 THEN now() - (s.n || ' seconds')::interval ELSE now() + interval '1 day' END, now() - (s.n || ' minutes')::interval
FROM generate_series(1, 200) s(n) JOIN c12116_issue i ON i.g = 1 + (s.n * 17) % 1500;
-- Named rows. Issue 1: active project, in_progress. Issue 3: frozen project.
-- Issue 1001: active project, in_progress. Issue 1010: cancelled, active
-- project. Issues 1001 and 1010 get no system rules from the bulk insert below.
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, next_fire_at, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'want-in due one-shot', 'at', 'once', true, now() - interval '1 minute', now() FROM c12116_issue i WHERE i.g = 1;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, condition, next_fire_at, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'want-out frozen project condition', 'event', 'once', true, '{"type":"other_issue"}'::jsonb, now() - interval '1 minute', now() FROM c12116_issue i WHERE i.g = 3;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, next_fire_at, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'want-out event rule without condition', 'event', 'once', true, now() - interval '1 minute', now() FROM c12116_issue i WHERE i.g = 1;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, paused_reason, system_rule, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'want-in rate paused on open issue', 'event', 'continuous', false, 'rate', 'pr_merged', now() FROM c12116_issue i WHERE i.g = 1001;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, paused_reason, system_rule, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'want-out rate paused on cancelled issue', 'event', 'continuous', false, 'rate', 'pr_merged', now() FROM c12116_issue i WHERE i.g = 1010;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, paused_reason, system_rule, updated_at)
SELECT gen_random_uuid(), :ws, i.id, 'want-out weekly guard paused', 'event', 'continuous', false, 'weekly_run_guard', 'pr_checks_passed', now() FROM c12116_issue i WHERE i.g = 1001;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, system_rule)
SELECT gen_random_uuid(), :ws, i.id, 'sys', 'event', 'continuous', true, r
FROM c12116_issue i, unnest(ARRAY['pr_needs_attention', 'pr_checks_failed', 'pr_merged', 'pr_checks_passed', 'pr_dequeued']) r
WHERE i.g <= 600 AND i.g % 3 <> 0;
`

func seedCHE12116(ctx context.Context, t *testing.T, tx pgx.Tx, seed string, vars map[string]string) {
	t.Helper()
	pairs := make([]string, 0, 2*len(vars))
	for k, v := range vars {
		pairs = append(pairs, ":"+k, "'"+v+"'::uuid")
	}
	for _, stmt := range strings.Split(strings.NewReplacer(pairs...).Replace(seed), ";\n") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
}

// firstColumnUUIDs runs a query and returns its first column (the row id) in
// result order.
func firstColumnUUIDs(ctx context.Context, t *testing.T, tx pgx.Tx, query string, args ...any) []string {
	t.Helper()
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		b, ok := vals[0].([16]byte)
		if !ok {
			t.Fatalf("first column is %T, want uuid", vals[0])
		}
		ids = append(ids, uuidTextCHE12116(b))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestCHE12116ListDueWakeupsSingleScan(t *testing.T) {
	ctx, tx := oracleTx(t)

	vars := map[string]string{}
	var ws, ag, frozen, active string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('due-scan', 'due-scan-12116', 'DS1') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode) VALUES ($1::uuid, 'ag-due', 'local') RETURNING id::text`, ws).Scan(&ag); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text, gen_random_uuid()::text`).Scan(&frozen, &active); err != nil {
		t.Fatal(err)
	}
	vars["ws"], vars["ag"], vars["frozen"], vars["active"] = ws, ag, frozen, active
	seedCHE12116(ctx, t, tx, che12116DueSeed, vars)
	for _, tbl := range []string{"issue_wakeup", "issue", "project"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	wsIDs := []pgtype.UUID{mustParseUUIDCHE12116(t, ws)}
	// Every due row of the fixture: the result must match the legacy query
	// row for row, and the named rows must land on the right side.
	all, err := New(tx).ListDueWakeups(ctx, ListDueWakeupsParams{WorkspaceIds: wsIDs, SkipIds: []pgtype.UUID{}, RowLimit: 10000})
	if err != nil {
		t.Fatal(err)
	}
	legacy := firstColumnUUIDs(ctx, t, tx, legacyListDueWakeupsCHE12116, wsIDs, []pgtype.UUID{}, 10000)
	if len(all) != len(legacy) {
		t.Fatalf("ListDueWakeups returned %d rows, legacy query %d", len(all), len(legacy))
	}
	seen := map[string]bool{}
	for i, w := range all {
		if got := uuidTextCHE12116(w.ID.Bytes); got != legacy[i] {
			t.Fatalf("row %d: got %s, legacy query %s", i, got, legacy[i])
		}
		seen[w.Instruction] = true
	}
	// 600 active condition checks + 60 schedules + 150 expired rules, after
	// the frozen project's third, plus the named want-in rows.
	if len(all) < 500 {
		t.Fatalf("fixture produced only %d due rows; the seed no longer exercises the backlog", len(all))
	}
	for _, name := range []string{"want-in due one-shot", "want-in rate paused on open issue"} {
		if !seen[name] {
			t.Fatalf("missing %q in ListDueWakeups", name)
		}
	}
	for _, name := range []string{"want-out frozen project condition", "want-out event rule without condition", "want-out rate paused on cancelled issue", "want-out weekly guard paused"} {
		if seen[name] {
			t.Fatalf("unexpected %q in ListDueWakeups", name)
		}
	}
	if all[0].Kind != "at" {
		t.Fatalf("first row kind %q, want a due one-shot first (CHE-5252)", all[0].Kind)
	}

	// The scheduler's batch: every workspace (the scheduler passes no
	// workspace filter) at its row limit.
	params := ListDueWakeupsParams{SkipIds: []pgtype.UUID{}, RowLimit: 100}
	spy := &sqlSpy{DBTX: tx}
	if _, err := New(spy).ListDueWakeups(ctx, params); err != nil {
		t.Fatal(err)
	}
	stats, raw, err := runDetailedExplain(ctx, tx, spy.sql, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := runDetailedExplain(ctx, tx, legacyListDueWakeupsCHE12116, nil, []pgtype.UUID{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListDueWakeups legacy: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
		before.rowsExamined, before.buffers, before.totalCost, before.executionMs, before.seqScans, before.indexes)
	t.Logf("ListDueWakeups current: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
		stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)

	if containsString(stats.indexes, "issue_wakeup_id_idx") {
		t.Fatalf("ListDueWakeups re-reads candidates through issue_wakeup_id_idx:\n%s", raw)
	}
	if containsString(stats.seqScans, "issue_wakeup") {
		t.Fatalf("unexpected Seq Scan on issue_wakeup:\n%s", raw)
	}
	for _, idx := range []string{"issue_wakeup_due_idx", "issue_wakeup_expiry_idx", "idx_issue_wakeup_paused_reason"} {
		if !containsString(stats.indexes, idx) {
			t.Fatalf("expected %s in plan, got %v\n%s", idx, stats.indexes, raw)
		}
	}
	if stats.buffers*3 > before.buffers {
		t.Fatalf("ListDueWakeups touched %d buffers, legacy %d: want at most a third\n%s", stats.buffers, before.buffers, raw)
	}
	// The paused-workspace receipt probe is costed for every scanned row, as
	// it was for every joined row before, so the estimate stays near the
	// legacy one while the buffers drop. The server pool runs with jit off.
	if stats.totalCost > 1.5*before.totalCost {
		t.Fatalf("ListDueWakeups totalCost %.1f above 1.5x legacy %.1f", stats.totalCost, before.totalCost)
	}
	if stats.executionMs >= 200 {
		t.Fatalf("ListDueWakeups execution %.2f ms >= 200 ms", stats.executionMs)
	}
}

// legacyListNextTurnLegacyProbeCHE12116 is the legacy-receipt probe of
// ListNextTurnPREvents before CHE-12116: one probe by head SHA for pending and
// carried receipts alike, with no event-kind gate.
const legacyListNextTurnLegacyProbeCHE12116 = `  AND NOT EXISTS (
      SELECT 1
      FROM issue_wakeup lw
      JOIN issue_wakeup_receipt lr ON lr.wakeup_id = lw.id
      LEFT JOIN agent_task_queue lt ON lt.id = lr.task_id
      WHERE lw.issue_id = e.issue_id
        AND lr.payload->>'head_sha' = e.head_sha
        AND lr.payload->>'repo_owner' = pr.repo_owner
        AND lr.payload->>'repo_name' = pr.repo_name
        AND lr.payload->>'pr_number' = pr.pr_number::text
        AND ((e.kind = 'checks_failed' AND lw.system_rule = 'pr_checks_failed' AND lr.event_type = 'pr.checks_failed')
             OR (e.kind = 'conflict' AND lw.system_rule = 'pr_needs_attention' AND lr.event_type = 'pr.mergeability'
                 AND lr.payload->>'merge_state' = 'DIRTY' AND COALESCE(lr.payload->>'base_sha', '') = e.base_sha))
        AND (lr.processed_at IS NULL OR lt.status IN ('queued', 'dispatched') OR lt.started_at IS NOT NULL)
      OFFSET 0)
`

// legacyNextTurnQueryCHE12116 is the current statement with its two legacy
// probes swapped back for the single pre-CHE-12116 probe.
func legacyNextTurnQueryCHE12116(t *testing.T) string {
	t.Helper()
	const marker = "  -- Legacy rule receipts for this head hold the event too"
	start := strings.Index(listNextTurnPREvents, marker)
	if start < 0 {
		t.Fatal("ListNextTurnPREvents lost its split legacy-receipt probes")
	}
	const tail = "      OFFSET 0)\n"
	first := strings.Index(listNextTurnPREvents[start:], tail)
	second := -1
	if first >= 0 {
		second = strings.Index(listNextTurnPREvents[start+first+len(tail):], tail)
	}
	if first < 0 || second < 0 {
		t.Fatal("ListNextTurnPREvents legacy-receipt probes changed shape")
	}
	end := start + first + len(tail) + second + len(tail)
	probes := listNextTurnPREvents[start:end]
	for _, want := range []string{"lr.processed_at IS NULL", "lr.task_id IS NOT NULL", "e.kind IN ('checks_failed', 'conflict')"} {
		if strings.Count(probes, want) == 0 {
			t.Fatalf("legacy-receipt probes lost %q", want)
		}
	}
	return listNextTurnPREvents[:start] + legacyListNextTurnLegacyProbeCHE12116 + listNextTurnPREvents[end:]
}

// che12116PREventSeed is a PR-event history: four settled (delivered or
// superseded) events per PR, a small set of pending events across the three
// statuses the fallback bridge selects, and the legacy rule receipts of each
// pending checks_failed or conflict head. Almost all of those receipts were
// processed with no run, so they can never hold an event. Three PRs are named:
// PR 11 (checks_failed) is held by a pending legacy receipt, PR 31 (conflict)
// by a receipt on a queued run, and PR 91 (checks_failed) only by a receipt on
// a run that ended without starting, which does not hold it.
const che12116PREventSeed = `
CREATE TEMP TABLE c12116_pr ON COMMIT DROP AS SELECT gen_random_uuid() AS id, gen_random_uuid() AS issue_id, g FROM generate_series(1, 2500) g;
INSERT INTO issue (id, workspace_id, number, title, status, creator_type, creator_id, assignee_type, assignee_id)
SELECT issue_id, :ws, g, 'pr issue ' || g, 'in_progress', 'agent', :ag, 'agent', :ag FROM c12116_pr;
INSERT INTO github_pull_request (id, workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at, head_sha)
SELECT id, :ws, 1, 'acme', 'repo', g, 'pr ' || g, CASE WHEN g % 3 = 0 THEN 'merged' ELSE 'open' END, 'https://example.invalid/' || g, now(), now(), md5(g::text)
FROM c12116_pr;
INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, enabled, system_rule)
SELECT gen_random_uuid(), :ws, p.issue_id, 'sys', 'event', 'continuous', true, r
FROM c12116_pr p, unnest(ARRAY['pr_needs_attention', 'pr_checks_failed']) r;
INSERT INTO issue_pr_event (workspace_id, issue_id, pull_request_id, kind, head_sha, observed_at, dedupe_key, status)
SELECT :ws, p.issue_id, p.id, (ARRAY['head_changed', 'checks_failed', 'conflict', 'ready'])[k], md5(p.g::text || k),
       now() - ((p.g * 4 + k) || ' minutes')::interval, 'settled-' || k, CASE WHEN k % 2 = 0 THEN 'delivered' ELSE 'superseded' END
FROM c12116_pr p, generate_series(1, 4) k;
INSERT INTO issue_pr_event (workspace_id, issue_id, pull_request_id, kind, head_sha, observed_at, dedupe_key, status)
SELECT :ws, p.issue_id, p.id, (ARRAY['closed', 'checks_failed', 'head_changed', 'conflict'])[1 + (p.g / 10) % 4], md5(p.g::text || 'pending'),
       now() - (p.g || ' seconds')::interval, 'pending', (ARRAY['next_turn', 'notified', 'accepted'])[1 + p.g % 3]
FROM c12116_pr p WHERE p.g % 10 = 1;
INSERT INTO issue_wakeup_receipt (id, wakeup_id, revision, event_key, event_type, payload, processed_at)
SELECT gen_random_uuid(), w.id, 1, 'legacy-' || p.g || '-' || k,
       CASE WHEN e.kind = 'checks_failed' THEN 'pr.checks_failed' ELSE 'pr.mergeability' END,
       jsonb_build_object('head_sha', e.head_sha, 'repo_owner', 'acme', 'repo_name', 'repo', 'pr_number', p.g::text,
                          'merge_state', 'DIRTY', 'base_sha', '', 'detail', repeat('x', 200)),
       now()
FROM c12116_pr p
JOIN issue_pr_event e ON e.pull_request_id = p.id AND e.dedupe_key = 'pending'
JOIN issue_wakeup w ON w.issue_id = p.issue_id
 AND w.system_rule = CASE WHEN e.kind = 'checks_failed' THEN 'pr_checks_failed' ELSE 'pr_needs_attention' END
CROSS JOIN generate_series(1, 300) k
WHERE e.kind IN ('checks_failed', 'conflict');
INSERT INTO agent_runtime (id, workspace_id, name, runtime_mode, provider) VALUES (gen_random_uuid(), :ws, 'rt-nt', 'local', 'x');
INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, started_at, completed_at)
SELECT gen_random_uuid(), :ag, (SELECT id FROM agent_runtime WHERE workspace_id = :ws), p.issue_id, CASE WHEN p.g = 31 THEN 'queued' ELSE 'cancelled' END, NULL, CASE WHEN p.g = 31 THEN NULL ELSE now() END
FROM c12116_pr p WHERE p.g IN (31, 91);
INSERT INTO issue_wakeup_receipt (id, wakeup_id, revision, event_key, event_type, payload, task_id, processed_at)
SELECT gen_random_uuid(), w.id, 1, 'held-' || p.g,
       CASE WHEN e.kind = 'checks_failed' THEN 'pr.checks_failed' ELSE 'pr.mergeability' END,
       jsonb_build_object('head_sha', e.head_sha, 'repo_owner', 'acme', 'repo_name', 'repo', 'pr_number', p.g::text,
                          'merge_state', 'DIRTY', 'base_sha', ''),
       t.id, CASE WHEN p.g = 11 THEN NULL ELSE now() END
FROM c12116_pr p
JOIN issue_pr_event e ON e.pull_request_id = p.id AND e.dedupe_key = 'pending'
JOIN issue_wakeup w ON w.issue_id = p.issue_id
 AND w.system_rule = CASE WHEN e.kind = 'checks_failed' THEN 'pr_checks_failed' ELSE 'pr_needs_attention' END
LEFT JOIN agent_task_queue t ON t.issue_id = p.issue_id
WHERE p.g IN (11, 31, 91);
`

func TestCHE12116ListNextTurnPREventsPendingOnly(t *testing.T) {
	ctx, tx := oracleTx(t)
	jitLimit := currentJITAboveCost(ctx, t, tx)

	legacyQuery := legacyNextTurnQueryCHE12116(t)

	var ws, ag string
	if err := tx.QueryRow(ctx, `INSERT INTO workspace (name, slug, issue_prefix) VALUES ('next-turn', 'next-turn-12116', 'NT1') RETURNING id::text`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO agent (workspace_id, name, runtime_mode) VALUES ($1::uuid, 'ag-nt', 'local') RETURNING id::text`, ws).Scan(&ag); err != nil {
		t.Fatal(err)
	}
	seedCHE12116(ctx, t, tx, che12116PREventSeed, map[string]string{"ws": ws, "ag": ag})
	for _, tbl := range []string{"issue_pr_event", "github_pull_request", "issue_wakeup", "issue_wakeup_receipt", "agent_task_queue", "issue"} {
		if _, err := tx.Exec(ctx, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	wsIDs := []pgtype.UUID{mustParseUUIDCHE12116(t, ws)}
	// Every selectable event: rows equal the single-probe form, and the named
	// PRs land on the right side.
	allEvents, err := New(tx).ListNextTurnPREvents(ctx, ListNextTurnPREventsParams{WorkspaceIds: wsIDs, RowLimit: 10000})
	if err != nil {
		t.Fatal(err)
	}
	legacyAll := firstColumnUUIDs(ctx, t, tx, legacyQuery, wsIDs, pgtype.Timestamptz{}, pgtype.UUID{}, int32(10000))
	if len(allEvents) != len(legacyAll) {
		t.Fatalf("ListNextTurnPREvents returned %d events, single legacy probe %d", len(allEvents), len(legacyAll))
	}
	prs := map[int32]bool{}
	for i, e := range allEvents {
		if got := uuidTextCHE12116(e.ID.Bytes); got != legacyAll[i] {
			t.Fatalf("event %d: got %s, single legacy probe %s", i, got, legacyAll[i])
		}
		prs[e.PrNumber] = true
	}
	if prs[11] {
		t.Fatal("PR 11 selected although a pending legacy receipt holds it")
	}
	if prs[31] {
		t.Fatal("PR 31 selected although a receipt on a queued run holds it")
	}
	if !prs[91] {
		t.Fatal("PR 91 not selected; its only receipt is on a run that ended without starting")
	}

	params := ListNextTurnPREventsParams{WorkspaceIds: wsIDs, RowLimit: 100}
	spy := &sqlSpy{DBTX: tx}
	events, err := New(spy).ListNextTurnPREvents(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("fixture produced no selectable events")
	}
	legacy := firstColumnUUIDs(ctx, t, tx, legacyQuery, spy.args...)
	if len(legacy) != len(events) {
		t.Fatalf("ListNextTurnPREvents returned %d events, legacy probe %d", len(events), len(legacy))
	}
	for i, e := range events {
		if got := uuidTextCHE12116(e.ID.Bytes); got != legacy[i] {
			t.Fatalf("event %d: got %s, legacy probe %s", i, got, legacy[i])
		}
		if e.Kind == "draft" || e.Kind == "ready" || e.Kind == "merged" {
			t.Fatalf("selected lifecycle kind %q", e.Kind)
		}
	}

	stats, raw, err := runDetailedExplain(ctx, tx, spy.sql, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := runDetailedExplain(ctx, tx, legacyQuery, spy.args...)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ListNextTurnPREvents single legacy probe: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
		before.rowsExamined, before.buffers, before.totalCost, before.executionMs, before.seqScans, before.indexes)
	t.Logf("ListNextTurnPREvents current: rowsExamined=%.0f buffers=%d totalCost=%.1f execMs=%.2f seqScans=%v indexes=%v",
		stats.rowsExamined, stats.buffers, stats.totalCost, stats.executionMs, stats.seqScans, stats.indexes)

	if !containsString(stats.indexes, "idx_issue_pr_event_next_turn_pending") {
		t.Fatalf("expected idx_issue_pr_event_next_turn_pending in plan, got %v\n%s", stats.indexes, raw)
	}
	if containsString(stats.seqScans, "issue_pr_event") {
		t.Fatalf("unexpected Seq Scan on issue_pr_event:\n%s", raw)
	}
	if containsString(stats.indexes, "issue_wakeup_receipt_head_sha_idx") {
		t.Fatalf("legacy-receipt probe reads every receipt of the head through issue_wakeup_receipt_head_sha_idx:\n%s", raw)
	}
	if stats.buffers*2 > before.buffers {
		t.Fatalf("split probes touched %d buffers, single probe %d: want at most half\n%s", stats.buffers, before.buffers, raw)
	}
	if stats.totalCost >= jitLimit {
		t.Fatalf("ListNextTurnPREvents totalCost %.1f >= jit_above_cost %.1f", stats.totalCost, jitLimit)
	}
	if stats.executionMs >= 200 {
		t.Fatalf("ListNextTurnPREvents execution %.2f ms >= 200 ms", stats.executionMs)
	}
}

func mustParseUUIDCHE12116(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	var u pgtype.UUID
	if err := u.Scan(s); err != nil {
		t.Fatal(fmt.Errorf("parse uuid %q: %w", s, err))
	}
	return u
}

func uuidTextCHE12116(b [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
