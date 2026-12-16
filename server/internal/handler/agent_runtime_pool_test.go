package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type poolFixture struct {
	agentID       string
	ownerID       string // owner of the agent and of the runtimes
	plainMemberID string
	rtA1, rtA2    string // provider pool_prov_a
	rtB           string // provider pool_prov_b
}

func newPoolRuntime(t *testing.T, workspaceID, provider, ownerID, visibility string) string {
	t.Helper()
	var id string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO agent_runtime (
			workspace_id, daemon_id, name, runtime_mode, provider, status,
			device_info, metadata, owner_id, visibility, last_seen_at
		)
		VALUES ($1, NULL, $2, 'cloud', $3, 'online', 'pool test', '{}'::jsonb, $4, $5, now())
		RETURNING id
	`, workspaceID, "pool-"+uuid.NewString()[:8], provider, ownerID, visibility).Scan(&id); err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_runtime_pool WHERE runtime_id = $1`, id)
		testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id = $1`, id)
	})
	return id
}

func newPoolAgent(t *testing.T, ownerID, runtimeID string) string {
	t.Helper()
	var id string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO agent (
			workspace_id, name, description, runtime_mode, runtime_config,
			runtime_id, visibility, max_concurrent_tasks, owner_id,
			instructions, custom_env, custom_args
		)
		VALUES ($1, $2, '', 'cloud', '{}'::jsonb, $3, 'private', 1, $4, '', '{}'::jsonb, '[]'::jsonb)
		RETURNING id
	`, testWorkspaceID, "pool-agent-"+uuid.NewString()[:8], runtimeID, ownerID).Scan(&id); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_runtime_pool WHERE agent_id = $1`, id)
		testPool.Exec(context.Background(), `DELETE FROM agent WHERE id = $1`, id)
	})
	return id
}

func newPoolFixture(t *testing.T) poolFixture {
	t.Helper()
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	f := poolFixture{ownerID: testUserID}
	if err := testPool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('Pool Plain Member', $1) RETURNING id`,
		"pool-plain-"+uuid.NewString()[:8]+"@multica.test").Scan(&f.plainMemberID); err != nil {
		t.Fatalf("create plain member: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, f.plainMemberID) })
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`, testWorkspaceID, f.plainMemberID); err != nil {
		t.Fatalf("add plain member: %v", err)
	}
	f.rtA1 = newPoolRuntime(t, testWorkspaceID, "pool_prov_a", f.ownerID, "public")
	f.rtA2 = newPoolRuntime(t, testWorkspaceID, "pool_prov_a", f.ownerID, "public")
	f.rtB = newPoolRuntime(t, testWorkspaceID, "pool_prov_b", f.ownerID, "public")
	f.agentID = newPoolAgent(t, f.ownerID, f.rtA1)
	return f
}

func putPool(actorID, agentID string, body map[string]any) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := newRequestAs(actorID, http.MethodPut, "/api/agents/"+agentID+"/runtime-pool", body)
	testHandler.SetAgentRuntimePool(w, withURLParam(req, "id", agentID))
	return w
}

func getPool(t *testing.T, actorID, agentID string) AgentRuntimePoolResponse {
	t.Helper()
	w := httptest.NewRecorder()
	req := newRequestAs(actorID, http.MethodGet, "/api/agents/"+agentID+"/runtime-pool", nil)
	testHandler.GetAgentRuntimePool(w, withURLParam(req, "id", agentID))
	if w.Code != http.StatusOK {
		t.Fatalf("GET pool: %d %s", w.Code, w.Body.String())
	}
	var resp AgentRuntimePoolResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode pool: %v", err)
	}
	return resp
}

func wantRefusal(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d: %s", w.Code, status, w.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["code"] != code {
		t.Fatalf("code = %q, want %q: %s", body["code"], code, w.Body.String())
	}
}

func poolMemberIDs(resp AgentRuntimePoolResponse, removed bool) []string {
	var ids []string
	for _, m := range resp.Members {
		if (m.RemovedAt != nil) == removed {
			ids = append(ids, m.RuntimeID)
		}
	}
	return ids
}

func setWorkspaceSettingForTest(t *testing.T, key, valueJSON string) {
	t.Helper()
	var original string
	dbfx.QueryRow(t, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&original)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $2::jsonb WHERE id = $1`, testWorkspaceID, original)
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object($2::text, $3::jsonb) WHERE id = $1`, testWorkspaceID, key, valueJSON)
}

// TestPoolWriteValidator pins the refusals of the pool write (plan CHE-12193
// section 12, step 3): workspace, runtime access, provider-neutral config and
// a single independence value until step 15. A refused write changes nothing.
func TestPoolWriteValidator(t *testing.T) {
	f := newPoolFixture(t)
	ctx := context.Background()

	t.Run("accepts runtimes of one provider and keeps the request order", func(t *testing.T) {
		w := putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA2, f.rtA1}})
		if w.Code != http.StatusOK {
			t.Fatalf("write: %d %s", w.Code, w.Body.String())
		}
		resp := getPool(t, f.ownerID, f.agentID)
		got := poolMemberIDs(resp, false)
		if len(got) != 2 || got[0] != f.rtA2 || got[1] != f.rtA1 {
			t.Fatalf("members = %v, want [%s %s]", got, f.rtA2, f.rtA1)
		}
		if resp.Members[0].Rank != 0 || resp.Members[1].Rank != 1 {
			t.Fatalf("ranks = %d, %d, want 0, 1", resp.Members[0].Rank, resp.Members[1].Rank)
		}
	})

	t.Run("refuses a runtime of another workspace", func(t *testing.T) {
		var foreignWS string
		if err := testPool.QueryRow(ctx, `
			INSERT INTO workspace (name, slug, description, issue_prefix)
			VALUES ('Pool Foreign', $1, '', 'PFX') RETURNING id`, "pool-foreign-"+uuid.NewString()[:8]).Scan(&foreignWS); err != nil {
			t.Fatalf("create foreign workspace: %v", err)
		}
		t.Cleanup(func() {
			testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE workspace_id = $1`, foreignWS)
			testPool.Exec(context.Background(), `DELETE FROM workspace WHERE id = $1`, foreignWS)
		})
		foreign := newPoolRuntime(t, foreignWS, "pool_prov_a", f.ownerID, "public")
		wantRefusal(t, putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1, foreign}}),
			http.StatusBadRequest, "pool_runtime_not_found")
	})

	t.Run("refuses a runtime the caller may not use", func(t *testing.T) {
		private := newPoolRuntime(t, testWorkspaceID, "pool_prov_a", f.plainMemberID, "private")
		wantRefusal(t, putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1, private}}),
			http.StatusForbidden, "pool_runtime_access")
	})

	t.Run("refuses a private runtime the agent owner may not use", func(t *testing.T) {
		// The caller (workspace owner) owns this private runtime, but the agent
		// belongs to another member who has no grant on it.
		private := newPoolRuntime(t, testWorkspaceID, "pool_prov_a", f.ownerID, "private")
		other := newPoolAgent(t, f.plainMemberID, f.rtA1)
		wantRefusal(t, putPool(f.ownerID, other, map[string]any{"runtime_ids": []string{f.rtA1, private}}),
			http.StatusForbidden, "pool_runtime_access")
	})

	t.Run("refuses duplicate runtimes", func(t *testing.T) {
		wantRefusal(t, putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1, f.rtA1}}),
			http.StatusBadRequest, "pool_runtime_duplicate")
	})

	t.Run("refuses a plain member who does not own the agent", func(t *testing.T) {
		w := putPool(f.plainMemberID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1}})
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403: %s", w.Code, w.Body.String())
		}
	})

	t.Run("two providers need a provider-neutral agent", func(t *testing.T) {
		neutral := newPoolAgent(t, f.ownerID, f.rtA1)
		// No review_independence: LabOf places pool_prov_* nowhere, so both
		// providers have the same (empty) value and only neutrality is tested.
		for _, set := range []struct {
			name, sql string
		}{
			{"model", `UPDATE agent SET model = 'some-model' WHERE id = $1`},
			{"thinking level", `UPDATE agent SET thinking_level = 'high' WHERE id = $1`},
			{"service tier", `UPDATE agent SET service_tier = 'fast' WHERE id = $1`},
			{"custom args", `UPDATE agent SET custom_args = '["--flag"]'::jsonb WHERE id = $1`},
			{"runtime config", `UPDATE agent SET runtime_config = '{"k":"v"}'::jsonb WHERE id = $1`},
			{"mcp config", `UPDATE agent SET mcp_config = '{"servers":{}}'::jsonb WHERE id = $1`},
			{"custom env", `UPDATE agent SET custom_env = '{"K":"v"}'::jsonb WHERE id = $1`},
		} {
			dbfx.Exec(t, set.sql, neutral)
			wantRefusal(t, putPool(f.ownerID, neutral, map[string]any{"runtime_ids": []string{f.rtA1, f.rtB}}),
				http.StatusUnprocessableEntity, "pool_config_not_neutral")
			// One provider is fine with the same config.
			if w := putPool(f.ownerID, neutral, map[string]any{"runtime_ids": []string{f.rtA1, f.rtA2}}); w.Code != http.StatusOK {
				t.Fatalf("%s: one-provider pool refused: %d %s", set.name, w.Code, w.Body.String())
			}
			dbfx.Exec(t, `UPDATE agent SET model = NULL, thinking_level = NULL, service_tier = NULL, custom_args = '[]'::jsonb,
				runtime_config = '{}'::jsonb, mcp_config = NULL, custom_env = '{}'::jsonb WHERE id = $1`, neutral)
		}
		if w := putPool(f.ownerID, neutral, map[string]any{"runtime_ids": []string{f.rtA1, f.rtB}}); w.Code != http.StatusOK {
			t.Fatalf("neutral agent, two providers: %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("refuses a pool of more than one independence value", func(t *testing.T) {
		setWorkspaceSettingForTest(t, "review_independence",
			`{"attribute":"team","rule":"reviewer_value_not_in_author_values","agent_values":{"pool_prov_a/*":"one","pool_prov_b/*":"two"}}`)
		a := newPoolAgent(t, f.ownerID, f.rtA1)
		wantRefusal(t, putPool(f.ownerID, a, map[string]any{"runtime_ids": []string{f.rtA1, f.rtB}}),
			http.StatusUnprocessableEntity, "pool_multi_value")
		// The same value on both providers is a single value.
		dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('review_independence',
			'{"attribute":"team","rule":"reviewer_value_not_in_author_values","agent_values":{"pool_prov_a/*":"one","pool_prov_b/*":"one"}}'::jsonb) WHERE id = $1`, testWorkspaceID)
		if w := putPool(f.ownerID, a, map[string]any{"runtime_ids": []string{f.rtA1, f.rtB}}); w.Code != http.StatusOK {
			t.Fatalf("single value across providers: %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("counts the primary runtime in the value set", func(t *testing.T) {
		setWorkspaceSettingForTest(t, "review_independence",
			`{"attribute":"team","rule":"reviewer_value_not_in_author_values","agent_values":{"pool_prov_a/*":"one","pool_prov_b/*":"two"}}`)
		a := newPoolAgent(t, f.ownerID, f.rtA1) // primary is provider a
		wantRefusal(t, putPool(f.ownerID, a, map[string]any{"runtime_ids": []string{f.rtB}}),
			http.StatusUnprocessableEntity, "pool_multi_value")
	})

	t.Run("a refused write changes nothing", func(t *testing.T) {
		a := newPoolAgent(t, f.ownerID, f.rtA1)
		if w := putPool(f.ownerID, a, map[string]any{"runtime_ids": []string{f.rtA1, f.rtA2}, "pool_mode": false}); w.Code != http.StatusOK {
			t.Fatalf("seed pool: %d %s", w.Code, w.Body.String())
		}
		wantRefusal(t, putPool(f.ownerID, a, map[string]any{"runtime_ids": []string{f.rtA1, uuid.NewString()}, "pool_mode": true}),
			http.StatusBadRequest, "pool_runtime_not_found")
		resp := getPool(t, f.ownerID, a)
		if resp.PoolMode {
			t.Fatal("pool_mode changed by a refused write")
		}
		if got := poolMemberIDs(resp, false); len(got) != 2 || got[0] != f.rtA1 || got[1] != f.rtA2 {
			t.Fatalf("members changed by a refused write: %v", got)
		}
	})
}

// TestPoolWriteValidatesThePrimaryLockedWithTheAgent: a concurrent agent
// update moves the primary runtime between the first read and the agent lock.
// The write must validate the primary it locked, not the one it first read.
func TestPoolWriteValidatesThePrimaryLockedWithTheAgent(t *testing.T) {
	f := newPoolFixture(t)
	setWorkspaceSettingForTest(t, "review_independence",
		`{"attribute":"team","rule":"reviewer_value_not_in_author_values","agent_values":{"pool_prov_a/*":"one","pool_prov_b/*":"two"}}`)
	a := newPoolAgent(t, f.ownerID, f.rtA1) // primary: provider a, value one

	fired := 0
	poolWriteBeforeAgentLockHook = func() {
		fired++
		if fired == 1 {
			dbfx.Exec(t, `UPDATE agent SET runtime_id = $2 WHERE id = $1`, a, f.rtB) // value two
		}
	}
	t.Cleanup(func() { poolWriteBeforeAgentLockHook = nil })

	// Pool of provider a only: valid against the stale primary, multi-value
	// against the locked one.
	wantRefusal(t, putPool(f.ownerID, a, map[string]any{"runtime_ids": []string{f.rtA2}}),
		http.StatusUnprocessableEntity, "pool_multi_value")
	if fired < 2 {
		t.Fatalf("hook fired %d times, want a retry after the primary moved", fired)
	}
	if got := poolMemberIDs(getPool(t, f.ownerID, a), false); len(got) != 0 {
		t.Fatalf("refused write left members %v", got)
	}
}

// TestPoolRemovalIsATombstone: a runtime dropped from the pool stays as a row
// with removed_at, so enrollment can tell an admin removal from a new runtime,
// and writing it again revives the row.
func TestPoolRemovalIsATombstone(t *testing.T) {
	f := newPoolFixture(t)
	if w := putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1, f.rtA2}}); w.Code != http.StatusOK {
		t.Fatalf("write: %d %s", w.Code, w.Body.String())
	}
	if w := putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA2}}); w.Code != http.StatusOK {
		t.Fatalf("shrink: %d %s", w.Code, w.Body.String())
	}
	resp := getPool(t, f.ownerID, f.agentID)
	if got := poolMemberIDs(resp, false); len(got) != 1 || got[0] != f.rtA2 {
		t.Fatalf("active = %v, want [%s]", got, f.rtA2)
	}
	if got := poolMemberIDs(resp, true); len(got) != 1 || got[0] != f.rtA1 {
		t.Fatalf("removed = %v, want [%s]", got, f.rtA1)
	}
	var rows int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_runtime_pool WHERE agent_id = $1`, f.agentID).Scan(&rows)
	if rows != 2 {
		t.Fatalf("pool rows = %d, want 2 (the removed member keeps its row)", rows)
	}
	if w := putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1, f.rtA2}}); w.Code != http.StatusOK {
		t.Fatalf("revive: %d %s", w.Code, w.Body.String())
	}
	resp = getPool(t, f.ownerID, f.agentID)
	if got := poolMemberIDs(resp, false); len(got) != 2 || got[0] != f.rtA1 || got[1] != f.rtA2 {
		t.Fatalf("active after revive = %v", got)
	}
	if got := poolMemberIDs(resp, true); len(got) != 0 {
		t.Fatalf("removed after revive = %v, want none", got)
	}
}

// TestPoolModeDefaultsOffAndIsWritable: existing agents are not in pool mode;
// pool_mode alone changes the flag and leaves the members alone.
func TestPoolModeDefaultsOffAndIsWritable(t *testing.T) {
	f := newPoolFixture(t)
	if resp := getPool(t, f.ownerID, f.agentID); resp.PoolMode || len(resp.Members) != 0 {
		t.Fatalf("new agent pool = %+v, want off and empty", resp)
	}
	if w := putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1, f.rtA2}}); w.Code != http.StatusOK {
		t.Fatalf("write members: %d %s", w.Code, w.Body.String())
	}
	if w := putPool(f.ownerID, f.agentID, map[string]any{"pool_mode": true}); w.Code != http.StatusOK {
		t.Fatalf("pool_mode on: %d %s", w.Code, w.Body.String())
	}
	resp := getPool(t, f.ownerID, f.agentID)
	if !resp.PoolMode || len(poolMemberIDs(resp, false)) != 2 {
		t.Fatalf("pool after pool_mode on = %+v", resp)
	}
	if w := putPool(f.ownerID, f.agentID, map[string]any{}); w.Code != http.StatusBadRequest {
		t.Fatalf("empty body: %d, want 400", w.Code)
	}
	// The primary runtime and the agent fields are unchanged.
	var rt string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, f.agentID).Scan(&rt)
	if rt != f.rtA1 {
		t.Fatalf("primary runtime = %s, want %s", rt, f.rtA1)
	}
}

func putTags(actorID, runtimeID string, body map[string]any) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := newRequestAs(actorID, http.MethodPut, "/api/runtimes/"+runtimeID+"/tags", body)
	testHandler.SetRuntimeTags(w, withURLParam(req, "runtimeId", runtimeID))
	return w
}

// TestRuntimeTagsWrite: tags are normalised (trimmed, lower-cased, sorted,
// de-duplicated), shown on the runtime response, and written by a runtime
// owner or a workspace admin only.
func TestRuntimeTagsWrite(t *testing.T) {
	f := newPoolFixture(t)

	w := putTags(f.ownerID, f.rtA1, map[string]any{"tags": []string{" GPU ", "gpu", "eu-west", "Mac"}})
	if w.Code != http.StatusOK {
		t.Fatalf("write tags: %d %s", w.Code, w.Body.String())
	}
	var resp AgentRuntimeResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if want := "eu-west,gpu,mac"; strings.Join(resp.Tags, ",") != want {
		t.Fatalf("tags = %v, want %s", resp.Tags, want)
	}
	var stored string
	dbfx.QueryRow(t, `SELECT array_to_string(tags, ',') FROM agent_runtime WHERE id = $1`, f.rtA1).Scan(&stored)
	if stored != "eu-west,gpu,mac" {
		t.Fatalf("stored tags = %q", stored)
	}

	for name, tags := range map[string][]string{
		"empty tag":    {""},
		"space inside": {"has space"},
		"too long":     {strings.Repeat("x", 33)},
		"bad char":     {"a/b"},
	} {
		if w := putTags(f.ownerID, f.rtA1, map[string]any{"tags": tags}); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, w.Code)
		}
	}
	many := make([]string, 17)
	for i := range many {
		many[i] = "t" + string(rune('a'+i))
	}
	if w := putTags(f.ownerID, f.rtA1, map[string]any{"tags": many}); w.Code != http.StatusBadRequest {
		t.Errorf("17 tags: status %d, want 400", w.Code)
	}

	if w := putTags(f.plainMemberID, f.rtA1, map[string]any{"tags": []string{"x"}}); w.Code != http.StatusForbidden {
		t.Errorf("plain member: status %d, want 403", w.Code)
	}
	if w := putTags(f.ownerID, f.rtA1, map[string]any{"tags": []string{}}); w.Code != http.StatusOK {
		t.Errorf("clear tags: status %d", w.Code)
	}
	dbfx.QueryRow(t, `SELECT array_to_string(tags, ',') FROM agent_runtime WHERE id = $1`, f.rtA1).Scan(&stored)
	if stored != "" {
		t.Fatalf("tags after clear = %q", stored)
	}
}

// TestPoolClearWithEmptyRuntimeIDsRemovesEveryMember: runtime_ids [] is a
// write, not an omission. Every active member becomes a tombstone, and the
// same write through GET shows an empty pool. Omitting runtime_ids leaves the
// members alone.
func TestPoolClearWithEmptyRuntimeIDsRemovesEveryMember(t *testing.T) {
	f := newPoolFixture(t)
	if w := putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{f.rtA1, f.rtA2}}); w.Code != http.StatusOK {
		t.Fatalf("write: %d %s", w.Code, w.Body.String())
	}
	if w := putPool(f.ownerID, f.agentID, map[string]any{"pool_mode": true}); w.Code != http.StatusOK {
		t.Fatalf("mode only: %d %s", w.Code, w.Body.String())
	}
	if got := poolMemberIDs(getPool(t, f.ownerID, f.agentID), false); len(got) != 2 {
		t.Fatalf("omitting runtime_ids changed the members: %v", got)
	}

	w := putPool(f.ownerID, f.agentID, map[string]any{"runtime_ids": []string{}})
	if w.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}
	var put AgentRuntimePoolResponse
	if err := json.NewDecoder(w.Body).Decode(&put); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if got := poolMemberIDs(put, false); len(got) != 0 {
		t.Fatalf("PUT response active = %v, want none", got)
	}
	resp := getPool(t, f.ownerID, f.agentID)
	if got := poolMemberIDs(resp, false); len(got) != 0 {
		t.Fatalf("GET active = %v, want none", got)
	}
	if got := poolMemberIDs(resp, true); len(got) != 2 {
		t.Fatalf("GET removed = %v, want both tombstones", got)
	}
	var active, total int
	dbfx.QueryRow(t, `SELECT count(*) FILTER (WHERE removed_at IS NULL), count(*) FROM agent_runtime_pool WHERE agent_id = $1`, f.agentID).Scan(&active, &total)
	if active != 0 || total != 2 {
		t.Fatalf("rows active/total = %d/%d, want 0/2", active, total)
	}
}

// TestWorkspaceDeleteRemovesPoolRowsOnly: deleting a workspace removes the
// active and the removed pool rows of its agents and leaves another
// workspace's pool rows alone.
func TestWorkspaceDeleteRemovesPoolRowsOnly(t *testing.T) {
	if testPool == nil {
		t.Skip("database not available")
	}
	f := newWorkspaceDeletePathFixture(t, "agent-runtime-pool")
	ctx := t.Context()
	var spareRuntime string
	if err := testPool.QueryRow(ctx, `
INSERT INTO agent_runtime (workspace_id, name, runtime_mode, provider, status, device_info, metadata, owner_id)
VALUES ($1, 'victim spare runtime', 'cloud', 'delete-test', 'offline', '', '{}'::jsonb, $2)
RETURNING id
`, f.victimID, testUserID).Scan(&spareRuntime); err != nil {
		t.Fatalf("create spare runtime: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = testPool.Exec(bg, `DELETE FROM agent_runtime_pool WHERE agent_id = ANY($1::uuid[])`, []string{f.victimAgent, f.neighbourAgent})
		_, _ = testPool.Exec(bg, `DELETE FROM agent_runtime WHERE id = $1`, spareRuntime)
	})
	for _, row := range []struct{ agent, runtime, removed string }{
		{f.victimAgent, f.victimRuntime, "NULL"},
		{f.victimAgent, spareRuntime, "now()"},
		{f.neighbourAgent, f.neighbourRuntime, "NULL"},
	} {
		if _, err := testPool.Exec(ctx, `INSERT INTO agent_runtime_pool (agent_id, runtime_id, rank, removed_at) VALUES ($1, $2, 0, `+row.removed+`)`, row.agent, row.runtime); err != nil {
			t.Fatalf("insert pool row: %v", err)
		}
	}

	w := httptest.NewRecorder()
	testHandler.DeleteWorkspace(w, withURLParam(newRequest(http.MethodDelete, "/api/workspaces/"+f.victimID, nil), "id", f.victimID))
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete workspace = %d %s, want 204", w.Code, w.Body.String())
	}
	count := func(agentID string) (n int) {
		t.Helper()
		if err := testPool.QueryRow(ctx, `SELECT count(*) FROM agent_runtime_pool WHERE agent_id = $1`, agentID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(f.victimAgent); n != 0 {
		t.Errorf("victim workspace left %d pool rows (active and removed)", n)
	}
	if n := count(f.neighbourAgent); n != 1 {
		t.Errorf("neighbour workspace has %d pool rows, want 1", n)
	}
}
