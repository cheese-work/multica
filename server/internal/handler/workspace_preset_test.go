package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sync"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type wsTargetJSON struct {
	Provider       string   `json:"provider"`
	Model          string   `json:"model"`
	ThinkingLevel  string   `json:"thinking_level"`
	ServiceTier    string   `json:"service_tier"`
	ContextArgs    []string `json:"context_args"`
	PreferredHosts []string `json:"preferred_hosts"`
}

type wsPresetJSON struct {
	Name               string         `json:"name"`
	Label              string         `json:"label"`
	Targets            []wsTargetJSON `json:"targets"`
	RequiredTags       []string       `json:"required_tags"`
	IsDefault          bool           `json:"is_default"`
	UserEdited         bool           `json:"user_edited"`
	AgentOverrideCount int            `json:"agent_override_count"`
}

func cleanupWorkspacePresets(t *testing.T) {
	t.Helper()
	del := func() {
		testPool.Exec(context.Background(), `DELETE FROM workspace_preset WHERE workspace_id = $1`, testWorkspaceID)
	}
	del()
	t.Cleanup(del)
}

func wsPresetCall(t *testing.T, h http.HandlerFunc, userID, method, path string, body any, params ...string) *testutil.Response {
	t.Helper()
	req := newRequest(method, path, body)
	if userID != "" {
		req.Header.Set("X-User-ID", userID)
	}
	return testutil.Call(t, h, withURLParams(req, append([]string{"id", testWorkspaceID}, params...)...))
}

func createWSPreset(t *testing.T, body map[string]any) *testutil.Response {
	t.Helper()
	return wsPresetCall(t, testHandler.CreateWorkspacePreset, "", "POST", "/api/workspaces/"+testWorkspaceID+"/presets", body)
}

func patchWSPreset(t *testing.T, name, rawBody string) *testutil.Response {
	t.Helper()
	var body any
	if err := json.Unmarshal([]byte(rawBody), &body); err != nil {
		t.Fatalf("bad test body %q: %v", rawBody, err)
	}
	return wsPresetCall(t, testHandler.UpdateWorkspacePreset, "", "PATCH", "/api/workspaces/"+testWorkspaceID+"/presets/"+name, body, "name", name)
}

func listWSPresets(t *testing.T) []wsPresetJSON {
	t.Helper()
	var out []wsPresetJSON
	wsPresetCall(t, testHandler.ListWorkspacePresets, "", "GET", "/api/workspaces/"+testWorkspaceID+"/presets", nil).Want(http.StatusOK).JSON(&out)
	return out
}

func wsPresetByName(t *testing.T, name string) wsPresetJSON {
	t.Helper()
	for _, p := range listWSPresets(t) {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("workspace preset %q not found", name)
	return wsPresetJSON{}
}

func deepTargets() []map[string]any {
	return []map[string]any{
		{"provider": "claude", "model": "claude-opus-5-5", "thinking_level": "high", "context_args": []string{"--autocompact", "300k"}, "preferred_hosts": []string{"host-b", "host-a"}},
		{"provider": "claude", "model": "claude-sonnet-5-5", "thinking_level": "low", "preferred_hosts": []string{}},
		{"provider": "codex", "model": "gpt-5.5", "thinking_level": "high", "service_tier": "fast", "preferred_hosts": []string{"host-c"}},
	}
}

// Step 5: the stored order of targets and of preferred hosts is kept through
// create, list, reorder and a PATCH that leaves them out.
func TestWorkspacePresetTargetsRoundTrip(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)

	created := createWSPreset(t, map[string]any{
		"name": "deep", "label": "Deep", "targets": deepTargets(), "required_tags": []string{"gpu", "linux"},
	}).Want(http.StatusCreated)
	var got wsPresetJSON
	created.JSON(&got)
	if got.Name != "deep" || got.Label != "Deep" || got.IsDefault || !got.UserEdited {
		t.Fatalf("created = %+v", got)
	}

	listed := wsPresetByName(t, "deep")
	wantModels := []string{"claude-opus-5-5", "claude-sonnet-5-5", "gpt-5.5"}
	for i, want := range wantModels {
		if listed.Targets[i].Model != want {
			t.Fatalf("target %d model = %q, want %q (stored order lost)", i, listed.Targets[i].Model, want)
		}
	}
	if !reflect.DeepEqual(listed.Targets[0].PreferredHosts, []string{"host-b", "host-a"}) {
		t.Fatalf("preferred_hosts = %v, want [host-b host-a] in the stored order", listed.Targets[0].PreferredHosts)
	}
	if !reflect.DeepEqual(listed.Targets[0].ContextArgs, []string{"--autocompact", "300k"}) || listed.Targets[1].ContextArgs != nil {
		t.Fatalf("context_args = %v / %v, want [--autocompact 300k] and null (inherit)", listed.Targets[0].ContextArgs, listed.Targets[1].ContextArgs)
	}
	if listed.Targets[2].ServiceTier != "fast" || !reflect.DeepEqual(listed.RequiredTags, []string{"gpu", "linux"}) {
		t.Fatalf("listed = %+v", listed)
	}

	// The row in the database keeps the same order.
	var stored []wsTargetJSON
	var raw []byte
	dbfx.QueryRow(t, `SELECT targets FROM workspace_preset WHERE workspace_id = $1 AND name = 'deep'`, testWorkspaceID).Scan(&raw)
	if err := json.Unmarshal(raw, &stored); err != nil || len(stored) != 3 || stored[2].Provider != "codex" {
		t.Fatalf("stored targets = %s (%v)", raw, err)
	}

	// Reorder: the PATCH replaces the list and the new order is the stored one.
	rev := deepTargets()
	rev[0], rev[2] = rev[2], rev[0]
	var raw2 []byte
	raw2, _ = json.Marshal(map[string]any{"targets": rev})
	patchWSPreset(t, "deep", string(raw2)).Want(http.StatusOK)
	after := wsPresetByName(t, "deep")
	if after.Targets[0].Model != "gpt-5.5" || after.Targets[2].Model != "claude-opus-5-5" {
		t.Fatalf("after reorder models = %q, %q, %q", after.Targets[0].Model, after.Targets[1].Model, after.Targets[2].Model)
	}

	// A PATCH without targets leaves them alone.
	patchWSPreset(t, "deep", `{"label":"Deeper"}`).Want(http.StatusOK)
	again := wsPresetByName(t, "deep")
	if again.Label != "Deeper" || !reflect.DeepEqual(again.Targets, after.Targets) || !reflect.DeepEqual(again.RequiredTags, []string{"gpu", "linux"}) {
		t.Fatalf("PATCH of label changed other fields: %+v", again)
	}

	wsPresetCall(t, testHandler.DeleteWorkspacePreset, "", "DELETE", "/api/workspaces/"+testWorkspaceID+"/presets/deep", nil, "name", "deep").Want(http.StatusNoContent)
	if n := len(listWSPresets(t)); n != 0 {
		t.Fatalf("%d presets left after delete", n)
	}

	// Each write left one audit row, with the target order readable in it.
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM workspace_audit_event WHERE workspace_id = $1 AND kind LIKE 'workspace.preset.%'`, testWorkspaceID)
	})
	for _, kind := range []string{"workspace.preset.create", "workspace.preset.update", "workspace.preset.delete"} {
		want := 1
		if kind == "workspace.preset.update" {
			want = 2 // the reorder and the label change
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM workspace_audit_event WHERE workspace_id = $1 AND kind = $2`, testWorkspaceID, kind); n != want {
			t.Errorf("%s audit rows = %d, want %d", kind, n, want)
		}
	}
	var order string
	dbfx.QueryRow(t, `SELECT after->>'targets' FROM workspace_audit_event WHERE workspace_id = $1 AND kind = 'workspace.preset.create'`, testWorkspaceID).Scan(&order)
	if order != "claude/claude-opus-5-5 > claude/claude-sonnet-5-5 > codex/gpt-5.5" {
		t.Errorf("create audit targets = %q", order)
	}
}

func TestWorkspacePresetAPIRefusals(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)
	one := []map[string]any{{"provider": "claude", "model": "claude-opus-5-5"}}

	createWSPreset(t, map[string]any{"name": "quick", "targets": one}).Want(http.StatusCreated)
	createWSPreset(t, map[string]any{"name": "quick", "targets": one}).Want(http.StatusConflict)
	createWSPreset(t, map[string]any{"name": "base", "targets": one}).Want(http.StatusBadRequest)
	createWSPreset(t, map[string]any{"name": "none", "targets": []map[string]any{}}).Want(http.StatusBadRequest)
	createWSPreset(t, map[string]any{"name": "bad-model", "targets": []map[string]any{{"provider": "claude", "model": "gpt-5.5"}}}).Want(http.StatusBadRequest)
	createWSPreset(t, map[string]any{"name": "extra", "targets": one, "custom_args": []string{"--yolo"}}).Want(http.StatusBadRequest)
	createWSPreset(t, map[string]any{"name": "extra2", "targets": []map[string]any{{"provider": "claude", "harness_mode": "x"}}}).Want(http.StatusBadRequest)
	patchWSPreset(t, "quick", `{"name":"renamed"}`).Want(http.StatusBadRequest)
	patchWSPreset(t, "missing", `{"label":"x"}`).Want(http.StatusNotFound)
	patchWSPreset(t, "quick", `{"targets":[]}`).Want(http.StatusBadRequest)
	if n := len(listWSPresets(t)); n != 1 {
		t.Fatalf("refused writes left %d presets, want 1", n)
	}

	// A plain member reads but cannot write.
	memberID, _ := addWorkflowTestMember(t, "preset-member")
	body := map[string]any{"name": "member-made", "targets": one}
	wsPresetCall(t, testHandler.CreateWorkspacePreset, memberID, "POST", "/api/workspaces/"+testWorkspaceID+"/presets", body).Want(http.StatusForbidden)
	wsPresetCall(t, testHandler.UpdateWorkspacePreset, memberID, "PATCH", "/api/workspaces/"+testWorkspaceID+"/presets/quick", map[string]any{"label": "x"}, "name", "quick").Want(http.StatusForbidden)
	wsPresetCall(t, testHandler.DeleteWorkspacePreset, memberID, "DELETE", "/api/workspaces/"+testWorkspaceID+"/presets/quick", nil, "name", "quick").Want(http.StatusForbidden)
	wsPresetCall(t, testHandler.ListWorkspacePresets, memberID, "GET", "/api/workspaces/"+testWorkspaceID+"/presets", nil).Want(http.StatusOK)
}

func TestWorkspacePresetDefaultIsExclusive(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)
	one := []map[string]any{{"provider": "claude"}}
	createWSPreset(t, map[string]any{"name": "a", "targets": one, "is_default": true}).Want(http.StatusCreated)
	createWSPreset(t, map[string]any{"name": "b", "targets": one, "is_default": true}).Want(http.StatusCreated)
	if wsPresetByName(t, "a").IsDefault || !wsPresetByName(t, "b").IsDefault {
		t.Fatal("the newest default must replace the old one")
	}
	patchWSPreset(t, "a", `{"is_default":true}`).Want(http.StatusOK)
	if !wsPresetByName(t, "a").IsDefault || wsPresetByName(t, "b").IsDefault {
		t.Fatal("PATCH is_default must move the default")
	}
}

// Studio shows how many agents override each workspace preset (plan section 6).
func TestWorkspacePresetListCountsAgentOverrides(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)
	createWSPreset(t, map[string]any{"name": "deep", "targets": []map[string]any{{"provider": "claude"}}}).Want(http.StatusCreated)
	createWSPreset(t, map[string]any{"name": "quick", "targets": []map[string]any{{"provider": "claude"}}}).Want(http.StatusCreated)
	// agent_preset has no foreign key to agent, so two agents' rows are enough.
	for _, name := range []string{"deep", "deep", "unrelated"} {
		dbfx.Exec(t, `INSERT INTO agent_preset (workspace_id, agent_id, name) VALUES ($1, gen_random_uuid(), $2)`, testWorkspaceID, name)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_preset WHERE workspace_id = $1 AND agent_id NOT IN (SELECT id FROM agent)`, testWorkspaceID)
	})

	if got := wsPresetByName(t, "deep").AgentOverrideCount; got != 2 {
		t.Fatalf("deep override count = %d, want 2", got)
	}
	if got := wsPresetByName(t, "quick").AgentOverrideCount; got != 0 {
		t.Fatalf("quick override count = %d, want 0", got)
	}
}

// The agent preset of the same name wins for that agent; another agent gets the
// workspace preset. Both through the real claim.
func TestAgentPresetWinsOverWorkspacePreset(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)
	createWSPreset(t, map[string]any{"name": "deep", "targets": []map[string]any{
		{"provider": "claude", "model": "claude-sonnet-5-5", "thinking_level": "high"},
	}}).Want(http.StatusCreated)

	t.Run("agent with an own preset of the same name", func(t *testing.T) {
		agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "medium")
		setPoolMode(t, agentID)
		addPreset(t, agentID, "deep", presetSpec{thinking: sp("low")})
		setDMPreset(t, sessionID, "deep")
		sendDirectChat(t, context.Background(), agentID, sessionID, "hello")
		s := readSnapshot(t, claimForkTask(t, runtimeID, daemonID).ID)
		if str(s.PresetName) != "deep" || str(s.Model) != "claude-opus-5-5" || str(s.Thinking) != "low" {
			t.Fatalf("snapshot = %+v, want the agent's own settings", s)
		}
	})

	t.Run("agent without one gets the workspace target", func(t *testing.T) {
		agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "medium")
		setPoolMode(t, agentID)
		setDMPreset(t, sessionID, "deep")
		sendDirectChat(t, context.Background(), agentID, sessionID, "hello")
		s := readSnapshot(t, claimForkTask(t, runtimeID, daemonID).ID)
		if str(s.PresetName) != "deep" || str(s.PresetSource) != "dm" || str(s.Model) != "claude-sonnet-5-5" || str(s.Thinking) != "high" {
			t.Fatalf("snapshot = %+v, want the workspace target", s)
		}
	})
}

// Step F: resolveClaimPreset takes the claiming runtime's provider and the
// target index, and the run's settings come from that target.
func TestResolverUsesTargetIndex(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)
	createWSPreset(t, map[string]any{"name": "deep", "targets": deepTargets()}).Want(http.StatusCreated)
	agentID, sessionID, _, _ := presetAgent(t, "claude", "claude-opus-5-5", "medium")
	setPoolMode(t, agentID)
	setDMPreset(t, sessionID, "deep")
	agent, err := testHandler.Queries.GetAgent(context.Background(), parseUUID(agentID))
	if err != nil {
		t.Fatalf("load agent: %v", err)
	}
	task := &db.AgentTaskQueue{ChatSessionID: parseUUID(sessionID)}

	for _, tc := range []struct {
		index           int
		provider, model string
		wantName        string
	}{
		{0, "claude", "claude-opus-5-5", "deep"},
		{1, "claude", "claude-sonnet-5-5", "deep"},
		{2, "codex", "gpt-5.5", "deep"},
		{2, "claude", "claude-opus-5-5", "base"}, // target 2 is for codex
		{9, "claude", "claude-opus-5-5", "base"}, // no such target
	} {
		res := testHandler.resolveClaimPreset(context.Background(), task, agent, tc.provider, tc.index)
		if res.Name != tc.wantName || res.Settings.Model != tc.model {
			t.Errorf("index %d on %s: name %q model %q, want %q %q (skips %v)", tc.index, tc.provider, res.Name, res.Settings.Model, tc.wantName, tc.model, res.Skips)
		}
	}
}

func setPoolMode(t *testing.T, agentID string) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent SET pool_mode = true WHERE id = $1`, agentID)
}

// Workspace presets are pool behaviour: an agent with pool_mode off never reads
// them, so a legacy agent that names one resolves as before (base settings).
func TestWorkspacePresetNeedsPoolMode(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)
	createWSPreset(t, map[string]any{"name": "deep", "targets": []map[string]any{
		{"provider": "claude", "model": "claude-sonnet-5-5", "thinking_level": "high"},
	}}).Want(http.StatusCreated)

	for _, tc := range []struct {
		name      string
		poolMode  bool
		wantModel string
	}{
		{"pool_mode off keeps base settings", false, "claude-opus-5-5"},
		{"pool_mode on takes the workspace target", true, "claude-sonnet-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "medium")
			if tc.poolMode {
				setPoolMode(t, agentID)
			}
			setDMPreset(t, sessionID, "deep")
			sendDirectChat(t, context.Background(), agentID, sessionID, "hello")
			s := readSnapshot(t, claimForkTask(t, runtimeID, daemonID).ID)
			if str(s.Model) != tc.wantModel {
				t.Fatalf("model = %q, want %q (snapshot %+v)", str(s.Model), tc.wantModel, s)
			}
		})
	}
}

// Two PATCHes to different fields at the same time must both land. Each round
// races a label change against a required_tags change.
func TestWorkspacePresetConcurrentPatchesKeepBoth(t *testing.T) {
	requireDB(t)
	cleanupWorkspacePresets(t)
	createWSPreset(t, map[string]any{"name": "race", "targets": deepTargets()}).Want(http.StatusCreated)

	for round := 0; round < 25; round++ {
		label := "label-" + string(rune('a'+round))
		tag := "tag-" + string(rune('a'+round))
		var wg sync.WaitGroup
		wg.Add(2)
		start := make(chan struct{})
		go func() {
			defer wg.Done()
			<-start
			patchWSPreset(t, "race", `{"label":"`+label+`"}`).Want(http.StatusOK)
		}()
		go func() {
			defer wg.Done()
			<-start
			patchWSPreset(t, "race", `{"required_tags":["`+tag+`"]}`).Want(http.StatusOK)
		}()
		close(start)
		wg.Wait()
		got := wsPresetByName(t, "race")
		if got.Label != label || !reflect.DeepEqual(got.RequiredTags, []string{tag}) {
			t.Fatalf("round %d: label %q tags %v, want %q [%s] (a PATCH overwrote the other)", round, got.Label, got.RequiredTags, label, tag)
		}
	}
}
