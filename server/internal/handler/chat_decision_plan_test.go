package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12146: plan and oracle tests for the two C00 daytime query drivers.

// legacyLatestRunContextSQL is ListLatestRunContextForChatSessions before the
// per-session index probe. It is the oracle for the result set.
const legacyLatestRunContextSQL = `
SELECT DISTINCT ON (t.chat_session_id) t.chat_session_id, t.context_tokens, t.context_window
FROM agent_task_queue t
JOIN chat_session cs ON cs.id = t.chat_session_id
WHERE t.chat_session_id = ANY($1::uuid[])
  AND t.status = 'completed'
  AND COALESCE(t.chat_compaction_epoch, 0) = cs.compaction_epoch
ORDER BY t.chat_session_id, t.completed_at DESC, t.id DESC`

// planNodes returns every node of an EXPLAIN (FORMAT JSON) plan tree.
func planNodes(node map[string]any) []map[string]any {
	nodes := []map[string]any{node}
	subplans, _ := node["Plans"].([]any)
	for _, sub := range subplans {
		nodes = append(nodes, planNodes(sub.(map[string]any))...)
	}
	return nodes
}

// explainGenericPlan runs EXPLAIN (ANALYZE, BUFFERS) with plan_cache_mode set on
// one connection, so the parameterized statement is planned without the values.
func explainGenericPlan(t *testing.T, mode, sql string, args ...any) (nodes []map[string]any, buffers float64) {
	t.Helper()
	ctx := context.Background()
	conn, err := testPool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET plan_cache_mode = "+mode); err != nil {
		t.Fatalf("set plan_cache_mode: %v", err)
	}
	defer conn.Exec(ctx, "RESET plan_cache_mode")
	var raw []byte
	if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
		t.Fatalf("explain: %v", err)
	}
	var doc []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		t.Fatalf("decode explain: %v\n%s", err, raw)
	}
	hit, _ := doc[0].Plan["Shared Hit Blocks"].(float64)
	read, _ := doc[0].Plan["Shared Read Blocks"].(float64)
	return planNodes(doc[0].Plan), hit + read
}

func seqScans(nodes []map[string]any, relation string) int {
	n := 0
	for _, node := range nodes {
		if node["Node Type"] == "Seq Scan" && node["Relation Name"] == relation {
			n++
		}
	}
	return n
}

type runContextRow struct {
	session uuid.UUID
	tokens  *int64
	window  *int64
}

func (r runContextRow) String() string {
	f := func(v *int64) string {
		if v == nil {
			return "NULL"
		}
		return fmt.Sprint(*v)
	}
	return fmt.Sprintf("%s tokens=%s window=%s", r.session, f(r.tokens), f(r.window))
}

func legacyRunContext(t *testing.T, ids []uuid.UUID) []runContextRow {
	t.Helper()
	rows, err := testPool.Query(context.Background(), legacyLatestRunContextSQL, ids)
	if err != nil {
		t.Fatalf("legacy query: %v", err)
	}
	defer rows.Close()
	var out []runContextRow
	for rows.Next() {
		var r runContextRow
		if err := rows.Scan(&r.session, &r.tokens, &r.window); err != nil {
			t.Fatalf("scan legacy: %v", err)
		}
		out = append(out, r)
	}
	return out
}

func currentRunContext(t *testing.T, ids []uuid.UUID) []runContextRow {
	t.Helper()
	pgIDs := make([]pgtype.UUID, len(ids))
	for i, id := range ids {
		pgIDs[i] = pgtype.UUID{Bytes: id, Valid: true}
	}
	rows, err := testHandler.Queries.ListLatestRunContextForChatSessions(context.Background(), pgIDs)
	if err != nil {
		t.Fatalf("ListLatestRunContextForChatSessions: %v", err)
	}
	var out []runContextRow
	for _, row := range rows {
		r := runContextRow{session: uuid.UUID(row.ChatSessionID.Bytes)}
		if row.ContextTokens.Valid {
			v := row.ContextTokens.Int64
			r.tokens = &v
		}
		if row.ContextWindow.Valid {
			v := row.ContextWindow.Int64
			r.window = &v
		}
		out = append(out, r)
	}
	return out
}

// chatOwner is the real agent and runtime the seeded DMs and runs point at.
type chatOwner struct{ agentID, runtimeID string }

func newChatOwner(t *testing.T) chatOwner {
	t.Helper()
	agentID, runtimeID, _ := createRuntimeGuardAgent(t, context.Background())
	return chatOwner{agentID: agentID, runtimeID: runtimeID}
}

// seedChatSession inserts a DM at the given epoch.
func seedChatSession(t *testing.T, owner chatOwner, epoch int) uuid.UUID {
	t.Helper()
	id := uuid.New()
	dbfx.Exec(t, `INSERT INTO chat_session (id, workspace_id, agent_id, creator_id, compaction_epoch) VALUES ($1, $2, $3, $4, $5)`,
		id, testWorkspaceID, owner.agentID, testUserID, epoch)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE chat_session_id = $1`, id)
		testPool.Exec(context.Background(), `DELETE FROM chat_session WHERE id = $1`, id)
	})
	return id
}

func seedChatRun(t *testing.T, owner chatOwner, session uuid.UUID, status string, epoch *int, completedAgoMin *int, tokens int) {
	t.Helper()
	dbfx.Exec(t, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, status, chat_compaction_epoch, completed_at, context_tokens, context_window)
		VALUES ($1, $7, $2, $3, $4, CASE WHEN $5::int IS NULL THEN NULL ELSE now() - ($5::int * interval '1 minute') END, $6, 200000)`,
		owner.agentID, session, status, epoch, completedAgoMin, tokens, owner.runtimeID)
}

// The rewritten query returns exactly the legacy result set, including the
// epoch bound, the failed-run exclusion, NULL columns, NULL epochs and ties.
func TestListLatestRunContext_MatchesLegacyOracle(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	owner := newChatOwner(t)
	// A: epoch 1; the newest completed run is epoch 0 (ignored), then epoch 1.
	a := seedChatSession(t, owner, 1)
	seedChatRun(t, owner, a, "completed", intp(0), intp(1), 111)
	seedChatRun(t, owner, a, "completed", intp(1), intp(5), 222)
	seedChatRun(t, owner, a, "completed", intp(1), intp(9), 333)
	seedChatRun(t, owner, a, "failed", intp(1), intp(2), 444)
	// B: epoch 2 with only older-epoch runs: omitted.
	b := seedChatSession(t, owner, 2)
	seedChatRun(t, owner, b, "completed", intp(1), intp(3), 555)
	// C: NULL task epoch counts as epoch 0.
	c := seedChatSession(t, owner, 0)
	seedChatRun(t, owner, c, "completed", nil, intp(4), 666)
	seedChatRun(t, owner, c, "completed", intp(0), intp(8), 777)
	// D: the latest run reported nothing; it stays with NULL columns.
	d := seedChatSession(t, owner, 0)
	seedChatRun(t, owner, d, "completed", intp(0), intp(6), 888)
	dbfx.Exec(t, `INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, status, chat_compaction_epoch, completed_at) VALUES ($1, $3, $2, 'completed', 0, now() - interval '1 minute')`, owner.agentID, d, owner.runtimeID)
	// E: two runs with the same completed_at: the larger id wins.
	e := seedChatSession(t, owner, 0)
	dbfx.Exec(t, `INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, status, chat_compaction_epoch, completed_at, context_tokens, context_window) VALUES
		($1, $3, $2, 'completed', 0, '2026-01-01T00:00:00Z', 1001, 200000),
		($1, $3, $2, 'completed', 0, '2026-01-01T00:00:00Z', 1002, 200000)`, owner.agentID, e, owner.runtimeID)
	// F: no runs at all; G: a completed run with NULL completed_at sorts first.
	f := seedChatSession(t, owner, 0)
	g := seedChatSession(t, owner, 0)
	seedChatRun(t, owner, g, "completed", intp(0), intp(2), 1201)
	seedChatRun(t, owner, g, "completed", intp(0), nil, 1202)

	ids := []uuid.UUID{a, b, c, d, e, f, g, uuid.New()}
	want := legacyRunContext(t, ids)
	got := currentRunContext(t, ids)
	if len(want) != 5 {
		t.Fatalf("oracle sanity: legacy returned %d rows, want 5 (A, C, D, E, G)", len(want))
	}
	if !reflect.DeepEqual(fmt.Sprint(got), fmt.Sprint(want)) {
		t.Fatalf("rewritten query diverges from legacy\n got: %v\nwant: %v", got, want)
	}
}

// With long run history per DM the query probes one index leaf per requested
// session; the legacy shape reads the history of every session.
func TestListLatestRunContext_PlanIsBoundedPerSession(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	const sessions, history = 12, 400
	owner := newChatOwner(t)
	var ids []uuid.UUID
	for i := 0; i < sessions; i++ {
		id := seedChatSession(t, owner, 1)
		ids = append(ids, id)
	}
	dbfx.Exec(t, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, chat_session_id, status, chat_compaction_epoch, completed_at, context_tokens, context_window)
		SELECT $3, $4, s, 'completed', 1, now() - (r * interval '1 minute'), r, 200000
		FROM unnest($1::uuid[]) s, generate_series(1, $2::int) r`, ids, history, owner.agentID, owner.runtimeID)
	dbfx.Exec(t, `ANALYZE agent_task_queue`)

	query := queryFromSQLFile(t, "ListLatestRunContextForChatSessions")
	for _, mode := range []string{"auto", "force_generic_plan"} {
		nodes, buffers := explainGenericPlan(t, mode, query, ids)
		if n := seqScans(nodes, "agent_task_queue"); n != 0 {
			t.Fatalf("%s: %d sequential scans on agent_task_queue", mode, n)
		}
		usesIndex := false
		for _, node := range nodes {
			if node["Index Name"] == "idx_agent_task_queue_chat_completed_latest" {
				usesIndex = true
				if loops, _ := node["Actual Loops"].(float64); loops != sessions {
					t.Errorf("%s: index probed %v times, want %d (one per session)", mode, loops, sessions)
				}
				if rows, _ := node["Actual Rows"].(float64); rows != 1 {
					t.Errorf("%s: %v rows per probe, want 1", mode, rows)
				}
			}
		}
		if !usesIndex {
			t.Fatalf("%s: plan does not use idx_agent_task_queue_chat_completed_latest", mode)
		}
		// 12 sessions x (a few index pages + 1 heap page) + the session lookup.
		if buffers > sessions*8 {
			t.Fatalf("%s: %v buffers for %d sessions, want <= %d", mode, buffers, sessions, sessions*8)
		}
		t.Logf("%s: %v buffers for %d sessions with %d runs each", mode, buffers, sessions, history)
	}

	_, legacyBuffers := explainGenericPlan(t, "auto", legacyLatestRunContextSQL, ids)
	_, newBuffers := explainGenericPlan(t, "auto", query, ids)
	t.Logf("legacy %v buffers, rewritten %v buffers", legacyBuffers, newBuffers)
	if newBuffers >= legacyBuffers {
		t.Fatalf("rewritten query reads %v buffers, legacy %v: no improvement", newBuffers, legacyBuffers)
	}
}

// queryFromSQLFile returns the statement of a sqlc query as written in
// pkg/db/queries, without comments, so the plan test cannot drift from it.
func queryFromSQLFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../../pkg/db/queries/chat.sql")
	if err != nil {
		t.Fatalf("read chat.sql: %v", err)
	}
	_, rest, ok := strings.Cut(string(raw), "-- name: "+name+" :many\n")
	if !ok {
		t.Fatalf("query %s not found", name)
	}
	body, _, _ := strings.Cut(rest, ";\n")
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// ListDecisionDeliveryRequests keeps its semantics (cancelled members included)
// and plans without scanning decision_request, with default and generic plans.
func TestListDecisionDeliveryRequests_UsesIndexUnderGenericPlan(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	workspace := uuid.New()
	t.Cleanup(func() { testPool.Exec(ctx, `DELETE FROM decision_request WHERE workspace_id = $1`, workspace) })

	// 6,000 rows of other intents, mostly cancelled, in the same workspace.
	dbfx.Exec(t, `
		INSERT INTO decision_request (workspace_id, issue_id, asking_agent_id, escalation_class, origin, authority, human_user_id, chat_session_id, status, decision_intent_id)
		SELECT $1, gen_random_uuid(), gen_random_uuid(), 'reversible', 'asked', 'human', gen_random_uuid(), gen_random_uuid(),
		       CASE WHEN g % 40 = 0 THEN 'open' ELSE 'cancelled' END, gen_random_uuid()
		FROM generate_series(1, 6000) g`, workspace)

	intent := uuid.New()
	var memberIDs []uuid.UUID
	for _, status := range []string{"cancelled", "open", "answered"} {
		id := uuid.New()
		memberIDs = append(memberIDs, id)
		dbfx.Exec(t, `
			INSERT INTO decision_request (id, workspace_id, issue_id, asking_agent_id, escalation_class, origin, authority, human_user_id, chat_session_id, status, decision_intent_id)
			VALUES ($1, $2, gen_random_uuid(), gen_random_uuid(), 'reversible', 'asked', 'human', gen_random_uuid(), gen_random_uuid(), $3, $4)`,
			id, workspace, status, intent)
	}
	// Same intent in another workspace and an agents-authority row never match.
	dbfx.Exec(t, `
		INSERT INTO decision_request (workspace_id, issue_id, asking_agent_id, escalation_class, origin, authority, status, decision_intent_id)
		VALUES (gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 'reversible', 'asked', 'agents', 'open', $1)`, intent)
	t.Cleanup(func() { testPool.Exec(ctx, `DELETE FROM decision_request WHERE decision_intent_id = $1`, intent) })
	dbfx.Exec(t, `ANALYZE decision_request`)

	pg := func(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }
	byIntent, err := testHandler.Queries.ListDecisionDeliveryRequests(ctx, db.ListDecisionDeliveryRequestsParams{WorkspaceID: pg(workspace), IntentID: pg(intent)})
	if err != nil {
		t.Fatalf("by intent: %v", err)
	}
	if len(byIntent) != 3 {
		t.Fatalf("by intent returned %d rows, want the 3 members including the cancelled one", len(byIntent))
	}
	byRequest, err := testHandler.Queries.ListDecisionDeliveryRequests(ctx, db.ListDecisionDeliveryRequestsParams{WorkspaceID: pg(workspace), RequestID: pg(memberIDs[0])})
	if err != nil || len(byRequest) != 1 || byRequest[0].ID.Bytes != memberIDs[0] {
		t.Fatalf("by request id: %v rows=%d", err, len(byRequest))
	}

	const query = `SELECT * FROM decision_request
WHERE authority = 'human' AND workspace_id = $1
  AND (decision_intent_id = $2::uuid OR id = $3::uuid)
ORDER BY id`
	for _, mode := range []string{"auto", "force_generic_plan", "force_custom_plan"} {
		for name, args := range map[string][]any{
			"intent":  {workspace, intent, nil},
			"request": {workspace, nil, memberIDs[0]},
		} {
			nodes, buffers := explainGenericPlan(t, mode, query, args...)
			if n := seqScans(nodes, "decision_request"); n != 0 {
				t.Fatalf("%s/%s: %d sequential scans on decision_request", mode, name, n)
			}
			if buffers > 40 {
				t.Fatalf("%s/%s: %v buffers, want a bounded index lookup (<= 40)", mode, name, buffers)
			}
			t.Logf("%s/%s: %v buffers", mode, name, buffers)
		}
	}
}
