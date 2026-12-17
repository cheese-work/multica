package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// snapshot is the run record of one claim generation (CHE-2247).
type snapshot struct {
	PresetName, PresetSource, Model, Thinking, Tier *string
	Skips, ContextArgs                              []byte
}

func readSnapshot(t *testing.T, taskID string) snapshot {
	t.Helper()
	var s snapshot
	dbfx.QueryRow(t, `
		SELECT preset_name, preset_source, preset_skips, claimed_model,
		       claimed_thinking_level, claimed_service_tier, claimed_context_args
		FROM agent_task_queue WHERE id = $1`, taskID).
		Scan(&s.PresetName, &s.PresetSource, &s.Skips, &s.Model, &s.Thinking, &s.Tier, &s.ContextArgs)
	return s
}

func (s snapshot) isEmpty() bool {
	return s.PresetName == nil && s.PresetSource == nil && s.Skips == nil && s.Model == nil &&
		s.Thinking == nil && s.Tier == nil && s.ContextArgs == nil
}

func str(p *string) string {
	if p == nil {
		return "<NULL>"
	}
	return *p
}

// presetAgent is a DM-ready agent on a runtime of the given provider with the
// given base settings.
func presetAgent(t *testing.T, provider, model, thinking string) (agentID, sessionID, runtimeID, daemonID string) {
	t.Helper()
	ctx := context.Background()
	agentID, sessionID, runtimeID, daemonID = setupDirectChatSession(t, ctx, "preset claim")
	dbfx.Exec(t, `UPDATE agent_runtime SET provider = $1 WHERE id = $2`, provider, runtimeID)
	dbfx.Exec(t, `UPDATE agent SET model = $1, thinking_level = $2 WHERE id = $3`, model, thinking, agentID)
	return
}

type presetSpec struct {
	model, thinking, tier *string
	ctxArgs               []string
	isDefault             bool
}

func sp(s string) *string { return &s }

func addPreset(t *testing.T, agentID, name string, p presetSpec) {
	t.Helper()
	params := db.CreateAgentPresetParams{
		WorkspaceID: parseUUID(testWorkspaceID), AgentID: parseUUID(agentID), Name: name, IsDefault: p.isDefault,
	}
	if p.model != nil {
		params.Model.String, params.Model.Valid = *p.model, true
	}
	if p.thinking != nil {
		params.ThinkingLevel.String, params.ThinkingLevel.Valid = *p.thinking, true
	}
	if p.tier != nil {
		params.ServiceTier.String, params.ServiceTier.Valid = *p.tier, true
	}
	if p.ctxArgs != nil {
		params.ContextArgs, _ = json.Marshal(p.ctxArgs)
	}
	if _, err := testHandler.Queries.CreateAgentPreset(context.Background(), params); err != nil {
		t.Fatalf("create preset %q: %v", name, err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_preset WHERE agent_id = $1`, agentID) })
}

func setDMPreset(t *testing.T, sessionID, name string) {
	t.Helper()
	dbfx.Exec(t, `UPDATE chat_session SET preset_name = $1 WHERE id = $2`, name, sessionID)
}

// finishTask frees the chat session so the next message can be claimed.
func finishTask(t *testing.T, taskID string) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, taskID)
}

func skipsOf(t *testing.T, s snapshot) []map[string]string {
	t.Helper()
	var out []map[string]string
	if err := json.Unmarshal(s.Skips, &out); err != nil {
		t.Fatalf("preset_skips %q: %v", s.Skips, err)
	}
	return out
}

// R1: the claim applies the DM preset and records requested and claimed.
func TestClaimPreset_DMPresetRecordsRequestedAndClaimed(t *testing.T) {
	requireDB(t)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "medium")
	addPreset(t, agentID, "fast", presetSpec{model: sp("claude-sonnet-5-5"), thinking: sp("low"), ctxArgs: []string{"--autocompact", "200k"}})
	setDMPreset(t, sessionID, "fast")
	sendDirectChat(t, context.Background(), agentID, sessionID, "hello")

	claimed := claimForkTask(t, runtimeID, daemonID)

	if a := claimed.Agent; a.Model != "claude-sonnet-5-5" || a.ThinkingLevel != "low" {
		t.Fatalf("daemon payload model/thinking = %q/%q, want the preset's", a.Model, a.ThinkingLevel)
	}
	if !reflect.DeepEqual(claimed.Agent.CustomArgs, []string{"--autocompact", "200k"}) {
		t.Fatalf("daemon payload custom_args = %q", claimed.Agent.CustomArgs)
	}
	s := readSnapshot(t, claimed.ID)
	if str(s.PresetName) != "fast" || str(s.PresetSource) != "dm" || str(s.Model) != "claude-sonnet-5-5" ||
		str(s.Thinking) != "low" || string(s.ContextArgs) != `["--autocompact", "200k"]` || string(s.Skips) != "[]" {
		t.Fatalf("snapshot = %+v (skips %s, ctx %s)", s, s.Skips, s.ContextArgs)
	}
	if claimed.ClaimedModel == nil || *claimed.ClaimedModel != "claude-sonnet-5-5" {
		t.Fatalf("claim response claimed_model = %v", claimed.ClaimedModel)
	}
}

// With no preset anywhere the run is recorded as base, with the agent row.
func TestClaimPreset_NoPresetRecordsBase(t *testing.T) {
	requireDB(t)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "high")
	sendDirectChat(t, context.Background(), agentID, sessionID, "hello")

	s := readSnapshot(t, claimForkTask(t, runtimeID, daemonID).ID)
	if str(s.PresetName) != "base" || str(s.PresetSource) != "base" || str(s.Model) != "claude-opus-5-5" || str(s.Thinking) != "high" {
		t.Fatalf("snapshot = %+v", s)
	}
}

// A successful claim records the context args the daemon is handed, even when
// they are inherited from the agent's custom_args (base, or a preset that sets
// none). Known-empty is `[]`; NULL is reserved for a failed snapshot write.
func TestClaimPreset_SnapshotRecordsInheritedContextArgs(t *testing.T) {
	requireDB(t)
	cases := []struct {
		name       string
		customArgs string
		preset     *presetSpec
		want       string
	}{
		{"base", `["--autocompact","100k","--add-dir","/safe"]`, nil, `["--autocompact", "100k"]`},
		{"model-only preset", `["--autocompact","100k","--add-dir","/safe"]`, &presetSpec{model: sp("claude-sonnet-5-5")}, `["--autocompact", "100k"]`},
		{"preset replaces", `["--autocompact","100k","--add-dir","/safe"]`, &presetSpec{ctxArgs: []string{"--autocompact", "200k"}}, `["--autocompact", "200k"]`},
		{"equals form", `["--autocompact=100k"]`, nil, `["--autocompact=100k"]`},
		{"no context args", `["--add-dir","/safe"]`, nil, `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "high")
			dbfx.Exec(t, `UPDATE agent SET custom_args = $1::jsonb WHERE id = $2`, tc.customArgs, agentID)
			if tc.preset != nil {
				addPreset(t, agentID, "p", *tc.preset)
				setDMPreset(t, sessionID, "p")
			}

			s, _ := claimAfter(t, agentID, sessionID, runtimeID, daemonID)

			if s.ContextArgs == nil || string(s.ContextArgs) != tc.want {
				t.Fatalf("claimed_context_args = %s, want %s", s.ContextArgs, tc.want)
			}
		})
	}
}

// I3 + I4: a preset changes only model, thinking level, service tier and
// context args. Everything else in the daemon payload is byte-equal, and the
// agent's sandbox flags keep their order.
func TestClaimPreset_OnlySettingsDifferFromBaseClaim(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "medium")
	dbfx.Exec(t, `UPDATE agent SET instructions = 'keep me', custom_env = '{"A":"1"}',
		custom_args = '["--sandbox","workspace-write","--autocompact","100k","--add-dir","/x"]' WHERE id = $1`, agentID)
	addPreset(t, agentID, "fast", presetSpec{model: sp("claude-sonnet-5-5"), thinking: sp("low"), ctxArgs: []string{"--autocompact", "200k"}})

	payload := func() map[string]any {
		var m map[string]any
		raw, _ := json.Marshal(claimForkTask(t, runtimeID, daemonID).Agent)
		_ = json.Unmarshal(raw, &m)
		return m
	}
	first := sendDirectChat(t, ctx, agentID, sessionID, "one")
	base := payload()
	finishTask(t, first)
	setDMPreset(t, sessionID, "fast")
	sendDirectChat(t, ctx, agentID, sessionID, "two")
	withPreset := payload()

	if got := withPreset["custom_args"]; !reflect.DeepEqual(got, []any{"--sandbox", "workspace-write", "--add-dir", "/x", "--autocompact", "200k"}) {
		t.Fatalf("custom_args = %v: sandbox flags must survive in order, only the context arg is replaced", got)
	}
	for _, k := range []string{"model", "thinking_level", "service_tier", "custom_args"} {
		delete(base, k)
		delete(withPreset, k)
	}
	if !reflect.DeepEqual(base, withPreset) {
		t.Fatalf("payload outside the four settings differs:\nbase   %v\npreset %v", base, withPreset)
	}
}

// I5: the task keeps its agent under any preset, and the vote gate reads the
// preset's model as the task's lab.
func TestClaimPreset_SameAgentAndPresetModelLabForVoteGate(t *testing.T) {
	requireDB(t)
	t.Setenv("MULTICA_VOTE_GATE_LABS", `{"claude/claude-opus-5-5":"anthropic","claude/claude-sonnet-5-5":"anthropic"}`)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "high")
	addPreset(t, agentID, "fast", presetSpec{model: sp("claude-sonnet-5-5")})
	setDMPreset(t, sessionID, "fast")
	sendDirectChat(t, context.Background(), agentID, sessionID, "hello")

	claimed := claimForkTask(t, runtimeID, daemonID)

	var taskAgent string
	dbfx.QueryRow(t, `SELECT agent_id FROM agent_task_queue WHERE id = $1`, claimed.ID).Scan(&taskAgent)
	if taskAgent != agentID || claimed.AgentID != agentID || claimed.Agent.ID != agentID {
		t.Fatalf("agent identity changed under a preset: task %s, response %s/%s, want %s", taskAgent, claimed.AgentID, claimed.Agent.ID, agentID)
	}
	if lab := voteLab("claude", str(readSnapshot(t, claimed.ID).Model)); lab != "anthropic" {
		t.Fatalf("vote lab of the claimed model = %q, want anthropic", lab)
	}
}

// An issue label preset:<name> wins over the agent default.
func TestClaimPreset_IssueLabelBeatsAgentDefault(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	runtimeID := createClaimReclaimRuntime(t, ctx, "Preset label runtime")
	daemonID := "preset-label-daemon"
	dbfx.Exec(t, `UPDATE agent_runtime SET provider = 'claude', daemon_id = $2 WHERE id = $1`, runtimeID, daemonID)
	agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Preset label agent")
	dbfx.Exec(t, `UPDATE agent SET model = 'claude-opus-5-5' WHERE id = $1`, agentID)
	addPreset(t, agentID, "dflt", presetSpec{thinking: sp("low"), isDefault: true})
	addPreset(t, agentID, "fast", presetSpec{thinking: sp("max")})
	var labelID string
	dbfx.QueryRow(t, `INSERT INTO issue_label (workspace_id, name, color) VALUES ($1, 'preset:fast', '#000') RETURNING id`, testWorkspaceID).Scan(&labelID)
	t.Cleanup(func() { testPool.Exec(ctx, `DELETE FROM issue_label WHERE id = $1`, labelID) })
	dbfx.Exec(t, `INSERT INTO issue_to_label (issue_id, label_id) VALUES ($1, $2)`, issueID, labelID)
	taskID := seedQueuedIssueTask(t, ctx, agentID, runtimeID, issueID)

	claimForkTask(t, runtimeID, daemonID)

	s := readSnapshot(t, taskID)
	if str(s.PresetName) != "fast" || str(s.PresetSource) != "issue_label" || str(s.Thinking) != "max" {
		t.Fatalf("snapshot = %+v", s)
	}
}

// staleCase claims after mutate() and expects the base row with a skip.
func claimAfter(t *testing.T, agentID, sessionID, runtimeID, daemonID string) (snapshot, AgentTaskResponse) {
	t.Helper()
	sendDirectChat(t, context.Background(), agentID, sessionID, "hello")
	claimed := claimForkTask(t, runtimeID, daemonID)
	return readSnapshot(t, claimed.ID), claimed
}

func wantSkip(t *testing.T, s snapshot, level, name, reason string) {
	t.Helper()
	want := map[string]string{"level": level, "name": name, "reason": reason}
	for _, got := range skipsOf(t, s) {
		if reflect.DeepEqual(got, want) {
			return
		}
	}
	t.Fatalf("preset_skips = %s, want to contain %v", s.Skips, want)
}

// E1: a Claude --autocompact preset goes stale when the agent is rebound to Codex.
func TestClaimPreset_E1_RebindMakesContextArgsStale(t *testing.T) {
	requireDB(t)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "high")
	addPreset(t, agentID, "big", presetSpec{ctxArgs: []string{"--autocompact", "200k"}, isDefault: true})
	dbfx.Exec(t, `UPDATE agent_runtime SET provider = 'codex' WHERE id = $1`, runtimeID)

	s, claimed := claimAfter(t, agentID, sessionID, runtimeID, daemonID)

	if str(s.PresetName) != "base" || str(s.PresetSource) != "base" || len(claimed.Agent.CustomArgs) != 0 {
		t.Fatalf("snapshot = %+v, custom_args %q: a stale preset must fall back to base", s, claimed.Agent.CustomArgs)
	}
	wantSkip(t, s, "agent_default", "big", "context_args")
}

// E2: a preset pinned to an old-lab model goes stale when the base moves to another lab.
func TestClaimPreset_E2_PinnedModelLabLock(t *testing.T) {
	requireDB(t)
	t.Setenv("MULTICA_VOTE_GATE_LABS", `{"claude/claude-x0":"X","claude/claude-x1":"X","claude/claude-y":"Y"}`)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-x0", "high")
	addPreset(t, agentID, "pin", presetSpec{model: sp("claude-x1"), isDefault: true})
	dbfx.Exec(t, `UPDATE agent SET model = 'claude-y' WHERE id = $1`, agentID)

	s, _ := claimAfter(t, agentID, sessionID, runtimeID, daemonID)

	if str(s.PresetSource) != "base" || str(s.Model) != "claude-y" {
		t.Fatalf("snapshot = %+v", s)
	}
	wantSkip(t, s, "agent_default", "pin", "lab")
}

// E3: a preset that inherits the model stays valid through same-lab and cross-lab base edits.
func TestClaimPreset_E3_InheritedModelFollowsBase(t *testing.T) {
	requireDB(t)
	t.Setenv("MULTICA_VOTE_GATE_LABS", `{"claude/claude-x0":"X","claude/claude-x1":"X","claude/claude-y":"Y"}`)
	for name, newBase := range map[string]string{"same lab": "claude-x1", "other lab": "claude-y"} {
		t.Run(name, func(t *testing.T) {
			agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-x0", "high")
			addPreset(t, agentID, "think", presetSpec{thinking: sp("max"), isDefault: true})
			dbfx.Exec(t, `UPDATE agent SET model = $1 WHERE id = $2`, newBase, agentID)

			s, _ := claimAfter(t, agentID, sessionID, runtimeID, daemonID)

			if str(s.PresetName) != "think" || str(s.PresetSource) != "agent_default" || str(s.Model) != newBase || str(s.Thinking) != "max" {
				t.Fatalf("snapshot = %+v", s)
			}
		})
	}
}

// E6: a tier-only preset goes stale on its own when a Codex agent is rebound to Claude.
func TestClaimPreset_E6_TierOnlyPresetStaleAfterRebind(t *testing.T) {
	requireDB(t)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "codex", "gpt-6.1-sol", "high")
	addPreset(t, agentID, "turbo", presetSpec{tier: sp("fast"), isDefault: true})
	dbfx.Exec(t, `UPDATE agent_runtime SET provider = 'claude' WHERE id = $1`, runtimeID)

	s, _ := claimAfter(t, agentID, sessionID, runtimeID, daemonID)

	if str(s.PresetSource) != "base" {
		t.Fatalf("snapshot = %+v", s)
	}
	wantSkip(t, s, "agent_default", "turbo", "service_tier")
}

// failSnapshotDB fails every snapshot write and passes the rest through.
type failSnapshotDB struct{ db.DBTX }

func (d failSnapshotDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "-- name: SetTaskClaimSnapshot") {
		return pgconn.CommandTag{}, errors.New("injected snapshot failure")
	}
	return d.DBTX.Exec(ctx, sql, args...)
}

// claimWithFailingSnapshot claims through a handler whose snapshot write fails.
func claimWithFailingSnapshot(t *testing.T, runtimeID, daemonID string) AgentTaskResponse {
	t.Helper()
	h := *testHandler
	h.Queries = db.New(failSnapshotDB{testPool})
	request := newDaemonTokenRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/claim", nil, testWorkspaceID, daemonID)
	request = withURLParam(request, "runtimeId", runtimeID)
	var response struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, h.ClaimTaskByRuntime, request).Want(http.StatusOK).JSON(&response)
	if response.Task == nil {
		t.Fatal("no task was claimed")
	}
	return *response.Task
}

// R2: a failed snapshot write leaves the record NULL and the claim still succeeds.
func TestClaimPreset_R2_SnapshotFailureLeavesNullAndClaims(t *testing.T) {
	requireDB(t)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "high")
	sendDirectChat(t, context.Background(), agentID, sessionID, "hello")

	claimed := claimWithFailingSnapshot(t, runtimeID, daemonID)

	if s := readSnapshot(t, claimed.ID); !s.isEmpty() {
		t.Fatalf("snapshot = %+v, want all NULL", s)
	}
	if claimed.ClaimedModel != nil {
		t.Fatalf("claim response claimed_model = %v, want null when unrecorded", *claimed.ClaimedModel)
	}
}

// agedClaim claims once with a preset, then ages the dispatch so the next
// claim reclaims it as a new generation. It returns task id and the old generation.
func agedClaim(t *testing.T, withPreset bool) (taskID, runtimeID, daemonID, agentID, oldGeneration string) {
	t.Helper()
	var sessionID string
	agentID, sessionID, runtimeID, daemonID = presetAgent(t, "claude", "claude-opus-5-5", "high")
	if withPreset {
		addPreset(t, agentID, "fast", presetSpec{model: sp("claude-sonnet-5-5")})
		setDMPreset(t, sessionID, "fast")
	}
	sendDirectChat(t, context.Background(), agentID, sessionID, "hello")
	taskID = claimForkTask(t, runtimeID, daemonID).ID
	dbfx.QueryRow(t, `SELECT dispatched_at::text FROM agent_task_queue WHERE id = $1`, taskID).Scan(&oldGeneration)
	dbfx.Exec(t, `UPDATE agent_task_queue SET dispatched_at = now() - interval '1 hour', prepare_lease_expires_at = now() - interval '1 minute' WHERE id = $1`, taskID)
	dbfx.QueryRow(t, `SELECT dispatched_at::text FROM agent_task_queue WHERE id = $1`, taskID).Scan(&oldGeneration)
	return
}

// G1: claim B (a reclaim) whose snapshot write fails must not inherit claim A's record.
func TestClaimPreset_G1_ReclaimThenSnapshotFailureIsNull(t *testing.T) {
	requireDB(t)
	taskID, runtimeID, daemonID, _, _ := agedClaim(t, true)
	if s := readSnapshot(t, taskID); str(s.PresetName) != "fast" {
		t.Fatalf("claim A snapshot = %+v", s)
	}

	reclaimed := claimWithFailingSnapshot(t, runtimeID, daemonID)

	if reclaimed.ID != taskID {
		t.Fatalf("reclaimed task %s, want %s", reclaimed.ID, taskID)
	}
	if s := readSnapshot(t, taskID); !s.isEmpty() {
		t.Fatalf("claim B snapshot = %+v, want all NULL (claim A's values must not survive)", s)
	}
}

// G2: a snapshot write that carries claim A's generation is refused after claim B.
func TestClaimPreset_G2_OldGenerationWriteIsRefused(t *testing.T) {
	requireDB(t)
	taskID, runtimeID, daemonID, _, _ := agedClaim(t, true)
	var oldAt db.AgentTaskQueue
	oldAt, _ = testHandler.Queries.GetAgentTask(context.Background(), parseUUID(taskID))
	reclaimed := claimForkTask(t, runtimeID, daemonID)
	if reclaimed.ID != taskID {
		t.Fatalf("reclaimed task %s, want %s", reclaimed.ID, taskID)
	}
	before := readSnapshot(t, taskID)

	rows, err := testHandler.Queries.SetTaskClaimSnapshot(context.Background(), db.SetTaskClaimSnapshotParams{
		ID: parseUUID(taskID), RuntimeID: oldAt.RuntimeID, DispatchedAt: oldAt.DispatchedAt,
		PresetName: pgtype.Text{String: "stale", Valid: true}, ClaimedModel: pgtype.Text{String: "stale", Valid: true},
	})
	if err != nil || rows != 0 {
		t.Fatalf("old-generation write: rows=%d err=%v, want 0 rows", rows, err)
	}
	if after := readSnapshot(t, taskID); !reflect.DeepEqual(before, after) {
		t.Fatalf("claim B snapshot changed: %+v -> %+v", before, after)
	}
}

// G3: returning a claim to the queue clears its snapshot.
func TestClaimPreset_G3_RequeueClearsSnapshot(t *testing.T) {
	requireDB(t)
	agentID, sessionID, runtimeID, daemonID := presetAgent(t, "claude", "claude-opus-5-5", "high")
	sendDirectChat(t, context.Background(), agentID, sessionID, "hello")
	claimed := claimForkTask(t, runtimeID, daemonID)
	task, _ := testHandler.Queries.GetAgentTask(context.Background(), parseUUID(claimed.ID))
	if s := readSnapshot(t, claimed.ID); s.isEmpty() {
		t.Fatal("claim wrote no snapshot")
	}

	if _, err := testHandler.Queries.RequeueAgentTaskAfterClaimFailure(context.Background(), db.RequeueAgentTaskAfterClaimFailureParams{
		TaskID: task.ID, RuntimeID: task.RuntimeID, DispatchedAt: task.DispatchedAt,
	}); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	if s := readSnapshot(t, claimed.ID); !s.isEmpty() {
		t.Fatalf("snapshot after requeue = %+v, want all NULL", s)
	}
}

// G4: every statement that writes dispatched_at also resets every snapshot
// column, so a future generation writer cannot skip the reset.
func TestClaimPreset_G4_EveryDispatchedAtWriterResetsSnapshot(t *testing.T) {
	columns := []string{"preset_name", "preset_source", "preset_skips", "claimed_model",
		"claimed_thinking_level", "claimed_service_tier", "claimed_context_args",
		"applied_model", "applied_thinking_level", "applied_service_tier", "applied_context_args", "applied_reported_at"}
	assign := regexp.MustCompile(`(?m)^\s*(SET\s+)?dispatched_at\s*=`)
	entries, err := os.ReadDir("../../pkg/db/queries")
	if err != nil {
		t.Fatal(err)
	}
	writers := 0
	for _, e := range entries {
		src, err := os.ReadFile("../../pkg/db/queries/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range strings.Split(string(src), "-- name: ")[1:] {
			if !assign.MatchString(stmt) {
				continue
			}
			writers++
			name, _, _ := strings.Cut(stmt, " ")
			for _, c := range columns {
				if !regexp.MustCompile(`\b` + c + `\s*=\s*NULL`).MatchString(stmt) {
					t.Errorf("%s writes dispatched_at without resetting %s", name, c)
				}
			}
		}
	}
	if writers < 4 {
		t.Fatalf("found %d dispatched_at writers, want at least the 4 known (claim, requeue, 2 reclaims)", writers)
	}
}

// onlinePresetAgent creates an agent on its own live online runtime in testWorkspaceID
// with workspace visibility so workflow routing and claim tests can reach it.
func onlinePresetAgent(t *testing.T, name, provider, model, thinking string) (agentID, runtimeID, daemonID string) {
	t.Helper()
	ctx := context.Background()
	runtimeID = createClaimReclaimRuntime(t, ctx, "rt-"+name)
	daemonID = "daemon-" + name + "-" + workflowTestSuffix()
	dbfx.Exec(t, `UPDATE agent_runtime SET provider = $1, daemon_id = $2, status = 'online', last_seen_at = now() WHERE id = $3`,
		provider, daemonID, runtimeID)
	agentID = dbfx.Agent(t, name+"-"+workflowTestSuffix(), runtimeID, testutil.Cols{
		"workspace_id":   testWorkspaceID,
		"visibility":     "workspace",
		"model":          model,
		"thinking_level": thinking,
	})
	return agentID, runtimeID, daemonID
}

// attachPresetLabel attaches `preset:<name>` to issueID and cleans up the label.
func attachPresetLabel(t *testing.T, issueID, name string) {
	t.Helper()
	var labelID string
	dbfx.QueryRow(t, `INSERT INTO issue_label (workspace_id, name, color) VALUES ($1, $2, '#000') RETURNING id`,
		testWorkspaceID, "preset:"+name).Scan(&labelID)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue_label WHERE id = $1`, labelID) })
	dbfx.Exec(t, `INSERT INTO issue_to_label (issue_id, label_id) VALUES ($1, $2)`, issueID, labelID)
}

func cleanupRoutingSettings(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'routing_agent' - 'background_agents' WHERE id = $1`, testWorkspaceID)
	})
}

// AC1: Routed direct HandlerAgent claims on todo, blocked, merged, and need_decision
// receive the workflow step preset and persist preset_source=workflow_step while
// keeping the routed agent as task.AgentID.
func TestClaimPreset_RoutedHandlerAgentStatuses(t *testing.T) {
	requireDB(t)
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	cleanupRoutingSettings(t)
	createTestCustomStatus(t, "merged", "started")
	createTestCustomStatus(t, "need_decision", "started")

	stepOwner, _, _ := onlinePresetAgent(t, "step-owner", "claude", "claude-opus-5-5", "high")
	primary, primaryRT, primaryDaemon := onlinePresetAgent(t, "routed-primary", "claude", "claude-opus-5-5", "high")
	override, overrideRT, overrideDaemon := onlinePresetAgent(t, "routed-override", "claude", "claude-opus-5-5", "high")

	addPreset(t, primary, "dflt", presetSpec{thinking: sp("low"), isDefault: true})
	addPreset(t, primary, "step-todo", presetSpec{model: sp("claude-sonnet-5-5"), thinking: sp("low"), ctxArgs: []string{"--autocompact", "100k"}})
	addPreset(t, primary, "step-blocked", presetSpec{model: sp("claude-sonnet-5-5"), thinking: sp("medium"), ctxArgs: []string{"--autocompact", "150k"}})
	addPreset(t, primary, "step-merged", presetSpec{thinking: sp("low"), ctxArgs: []string{"--autocompact", "120k"}})

	addPreset(t, override, "dflt", presetSpec{thinking: sp("low"), isDefault: true})
	addPreset(t, override, "step-need", presetSpec{model: sp("claude-sonnet-5-5"), thinking: sp("low"), ctxArgs: []string{"--autocompact", "80k"}})

	// Stored HandlerAgent points to stepOwner, NOT primary/override.
	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "step-todo"}, "instructions": "triage"},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "step-blocked"}, "instructions": "unblock"},
		{"status_key": "merged", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "step-merged"}, "instructions": "closeout"},
		{"status_key": "need_decision", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "step-need"}, "instructions": "decision"},
	}
	wf := createTestWorkflowSteps(t, "Routed Step Presets "+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "Routed Step Presets Project "+workflowTestSuffix())
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	putRoutingAgent(t, testWorkspaceID, map[string]any{
		"agent_id":  primary,
		"statuses":  []string{"todo", "blocked", "merged", "need_decision"},
		"overrides": map[string]string{"need_decision": override},
	}, nil).Want(http.StatusOK)

	cases := []struct {
		status       string
		wantAgent    string
		runtimeID    string
		daemonID     string
		wantPreset   string
		wantModel    string
		wantThinking string
		wantCtx      string
		wantArgs     []string
	}{
		{"todo", primary, primaryRT, primaryDaemon, "step-todo", "claude-sonnet-5-5", "low", `["--autocompact", "100k"]`, []string{"--autocompact", "100k"}},
		{"blocked", primary, primaryRT, primaryDaemon, "step-blocked", "claude-sonnet-5-5", "medium", `["--autocompact", "150k"]`, []string{"--autocompact", "150k"}},
		{"merged", primary, primaryRT, primaryDaemon, "step-merged", "claude-opus-5-5", "low", `["--autocompact", "120k"]`, []string{"--autocompact", "120k"}},
		{"need_decision", override, overrideRT, overrideDaemon, "step-need", "claude-sonnet-5-5", "low", `["--autocompact", "80k"]`, []string{"--autocompact", "80k"}},
	}

	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			issue := createIssueForTest(t, map[string]any{"title": "routed " + tc.status, "project_id": projectID, "status": "backlog"})
			updateIssueForTest(t, issue.ID, map[string]any{"status": tc.status}).Want(http.StatusOK)

			claimed := claimForkTask(t, tc.runtimeID, tc.daemonID)
			t.Cleanup(func() { finishTask(t, claimed.ID) })

			if claimed.AgentID != tc.wantAgent || claimed.Agent.ID != tc.wantAgent {
				t.Fatalf("claimed agent = %s/%s, want routed %s", claimed.AgentID, claimed.Agent.ID, tc.wantAgent)
			}
			if claimed.Agent.Model != tc.wantModel || claimed.Agent.ThinkingLevel != tc.wantThinking {
				t.Fatalf("claimed model/thinking = %q/%q, want %q/%q", claimed.Agent.Model, claimed.Agent.ThinkingLevel, tc.wantModel, tc.wantThinking)
			}
			if !reflect.DeepEqual(claimed.Agent.CustomArgs, tc.wantArgs) {
				t.Fatalf("claimed custom_args = %v, want %v", claimed.Agent.CustomArgs, tc.wantArgs)
			}

			s := readSnapshot(t, claimed.ID)
			if str(s.PresetName) != tc.wantPreset || str(s.PresetSource) != "workflow_step" ||
				str(s.Model) != tc.wantModel || str(s.Thinking) != tc.wantThinking ||
				string(s.ContextArgs) != tc.wantCtx || string(s.Skips) != "[]" {
				t.Fatalf("snapshot = %+v (skips %s, ctx %s), want %s via workflow_step", s, s.Skips, s.ContextArgs, tc.wantPreset)
			}
		})
	}
}

// AC2: Label precedence, agent-default/base fallback, direct/author/reviewer/squad
// handlers, project/workflow overrides, and comment-triggered exclusion.
func TestClaimPreset_PrecedenceOverridesAndCommentExclusion(t *testing.T) {
	requireDB(t)
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	cleanupRoutingSettings(t)
	createTestCustomStatus(t, "agent_review", "started")
	createTestCustomStatus(t, "investigating", "started")

	stepOwner, ownerRT, ownerDaemon := onlinePresetAgent(t, "co-owner", "claude", "claude-opus-5-5", "high")
	primary, _, _ := onlinePresetAgent(t, "co-primary", "claude", "claude-opus-5-5", "high")
	projAgent, projRT, projDaemon := onlinePresetAgent(t, "co-proj", "claude", "claude-opus-5-5", "high")
	authorAgent, authorRT, authorDaemon := onlinePresetAgent(t, "co-author", "claude", "claude-opus-5-5", "high")
	reviewerAgent, reviewerRT, reviewerDaemon := onlinePresetAgent(t, "co-reviewer", "claude", "claude-opus-5-5", "high")
	squadLeader, squadRT, squadDaemon := onlinePresetAgent(t, "co-leader", "claude", "claude-opus-5-5", "high")
	squadMember, memberRT, memberDaemon := onlinePresetAgent(t, "co-member", "claude", "claude-opus-5-5", "high")

	for _, id := range []string{stepOwner, primary, projAgent, authorAgent, reviewerAgent, squadLeader, squadMember} {
		addPreset(t, id, "dflt", presetSpec{thinking: sp("low"), isDefault: true})
		addPreset(t, id, "step-p", presetSpec{thinking: sp("max")})
		addPreset(t, id, "lbl-p", presetSpec{model: sp("claude-sonnet-5-5"), thinking: sp("medium")})
	}

	squadID := dbfx.Squad(t, "co-squad-"+workflowTestSuffix(), squadLeader, testutil.Cols{"handoff_mode": "leader"})
	dbfx.SquadMember(t, squadID, "agent", squadLeader, testutil.Cols{"role": "leader"})
	dbfx.SquadMember(t, squadID, "agent", squadMember, testutil.Cols{"role": "member"})

	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "step-p"}, "instructions": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author", "preset": "step-p"}, "instructions": "build"},
		{"status_key": "agent_review", "handler": map[string]any{"type": "reviewer", "preset": "step-p"}, "instructions": "review"},
		{"status_key": "investigating", "handler": map[string]any{"type": "squad", "id": squadID, "preset": "step-p"}, "instructions": "squad"},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "step-p"}, "instructions": "direct"},
	}
	wf := createTestWorkflowSteps(t, "Precedence WF "+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "Precedence Project "+workflowTestSuffix())
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	// Configure primary for todo, and project workflow override <wf.ID>:todo -> projAgent.
	// Note blocked is NOT in statuses, so blocked stays direct to stepOwner.
	putRoutingAgent(t, testWorkspaceID, map[string]any{
		"agent_id":  primary,
		"statuses":  []string{"todo"},
		"overrides": map[string]string{wf.ID + ":todo": projAgent},
	}, nil).Want(http.StatusOK)

	t.Run("workflow override selects routed projAgent", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": "override todo", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		claimed := claimForkTask(t, projRT, projDaemon)
		defer finishTask(t, claimed.ID)
		s := readSnapshot(t, claimed.ID)
		if claimed.AgentID != projAgent || str(s.PresetName) != "step-p" || str(s.PresetSource) != "workflow_step" {
			t.Fatalf("got agent=%s snapshot=%+v, want projAgent step-p via workflow_step", claimed.AgentID, s)
		}
	})

	t.Run("issue label overrides routed workflow_step and explicit base beats default", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": "label overrides step", "project_id": projectID, "status": "backlog"})
		attachPresetLabel(t, issue.ID, "lbl-p")
		updateIssueForTest(t, issue.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		claimed := claimForkTask(t, projRT, projDaemon)
		finishTask(t, claimed.ID)
		s := readSnapshot(t, claimed.ID)
		if str(s.PresetName) != "lbl-p" || str(s.PresetSource) != "issue_label" || str(s.Model) != "claude-sonnet-5-5" {
			t.Fatalf("label snapshot = %+v, want lbl-p via issue_label", s)
		}

		issueBase := createIssueForTest(t, map[string]any{"title": "base label overrides step", "project_id": projectID, "status": "backlog"})
		attachPresetLabel(t, issueBase.ID, "base")
		updateIssueForTest(t, issueBase.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		claimedBase := claimForkTask(t, projRT, projDaemon)
		defer finishTask(t, claimedBase.ID)
		sb := readSnapshot(t, claimedBase.ID)
		if str(sb.PresetName) != "base" || str(sb.PresetSource) != "issue_label" || str(sb.Thinking) != "high" {
			t.Fatalf("base label snapshot = %+v, want base via issue_label", sb)
		}
	})

	t.Run("direct unrouted agent step works on non-routed status", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": "direct blocked", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
		claimed := claimForkTask(t, ownerRT, ownerDaemon)
		defer finishTask(t, claimed.ID)
		s := readSnapshot(t, claimed.ID)
		if claimed.AgentID != stepOwner || str(s.PresetName) != "step-p" || str(s.PresetSource) != "workflow_step" {
			t.Fatalf("direct snapshot = %+v, want step-p via workflow_step", s)
		}
	})

	t.Run("comment-triggered claims exclude workflow_step across routed, direct, author, reviewer, squad", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": "comment exclusion", "project_id": projectID, "status": "backlog"})
		commentID := dbfx.Comment(t, issue.ID, "comment trigger")
		ctx := context.Background()

		// Routed HandlerAgent comment run (without label) -> agent_default
		taskID := seedQueuedIssueTask(t, ctx, projAgent, projRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'todo', trigger_comment_id = $2 WHERE id = $1`, taskID, commentID)
		claimed := claimForkTask(t, projRT, projDaemon)
		finishTask(t, claimed.ID)
		if s := readSnapshot(t, taskID); str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("routed comment without label = %+v, want dflt via agent_default", s)
		}

		// Direct (unrouted) HandlerAgent: the issue sits in the step's status and is assigned to
		// the claiming agent, so the same fixture gets the step preset without a trigger comment
		// (proves the comment run below is excluded by the comment, not by the identity rule).
		dbfx.Exec(t, `UPDATE issue SET status = 'blocked', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issue.ID, stepOwner)
		directPlain := seedQueuedIssueTask(t, ctx, stepOwner, ownerRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'blocked' WHERE id = $1`, directPlain)
		finishTask(t, claimForkTask(t, ownerRT, ownerDaemon).ID)
		if s := readSnapshot(t, directPlain); str(s.PresetName) != "step-p" || str(s.PresetSource) != "workflow_step" {
			t.Fatalf("direct run without comment = %+v, want step-p via workflow_step", s)
		}

		// Direct (unrouted) HandlerAgent comment run (without label) -> agent_default (CHE-11915)
		directTask := seedQueuedIssueTask(t, ctx, stepOwner, ownerRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'blocked', trigger_comment_id = $2 WHERE id = $1`, directTask, commentID)
		claimedDirect := claimForkTask(t, ownerRT, ownerDaemon)
		finishTask(t, claimedDirect.ID)
		if s := readSnapshot(t, directTask); str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("direct comment without label = %+v, want dflt via agent_default", s)
		}

		// Author/reviewer/squad comment runs -> agent_default
		dbfx.Exec(t, `INSERT INTO issue_step_assignee (issue_id, status_key, workspace_id, assignee_type, assignee_id, set_by_type) VALUES ($1, '$author', $2, 'agent', $3, 'agent')`,
			issue.ID, testWorkspaceID, authorAgent)
		t.Cleanup(func() { testPool.Exec(ctx, `DELETE FROM issue_step_assignee WHERE issue_id = $1`, issue.ID) })
		authorTask := seedQueuedIssueTask(t, ctx, authorAgent, authorRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'in_progress', trigger_comment_id = $2 WHERE id = $1`, authorTask, commentID)
		finishTask(t, claimForkTask(t, authorRT, authorDaemon).ID)
		if s := readSnapshot(t, authorTask); str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("author comment = %+v, want dflt via agent_default", s)
		}

		dbfx.Exec(t, `UPDATE issue SET status = 'agent_review', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issue.ID, reviewerAgent)
		revTask := seedQueuedIssueTask(t, ctx, reviewerAgent, reviewerRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'agent_review', trigger_comment_id = $2 WHERE id = $1`, revTask, commentID)
		finishTask(t, claimForkTask(t, reviewerRT, reviewerDaemon).ID)
		if s := readSnapshot(t, revTask); str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("reviewer comment = %+v, want dflt via agent_default", s)
		}

		squadCommentTask := seedQueuedIssueTask(t, ctx, squadLeader, squadRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'investigating', squad_id = $2, is_leader_task = true, trigger_comment_id = $3 WHERE id = $1`,
			squadCommentTask, squadID, commentID)
		finishTask(t, claimForkTask(t, squadRT, squadDaemon).ID)
		if s := readSnapshot(t, squadCommentTask); str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("squad comment = %+v, want dflt via agent_default", s)
		}

		// Non-comment squad leader gets workflow_step; squad member gets agent_default.
		squadStepTask := seedQueuedIssueTask(t, ctx, squadLeader, squadRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'investigating', squad_id = $2, is_leader_task = true WHERE id = $1`,
			squadStepTask, squadID)
		finishTask(t, claimForkTask(t, squadRT, squadDaemon).ID)
		if s := readSnapshot(t, squadStepTask); str(s.PresetName) != "step-p" || str(s.PresetSource) != "workflow_step" {
			t.Fatalf("squad step leader = %+v, want step-p via workflow_step", s)
		}

		squadMemberTask := seedQueuedIssueTask(t, ctx, squadMember, memberRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'investigating', squad_id = $2, is_leader_task = false WHERE id = $1`,
			squadMemberTask, squadID)
		finishTask(t, claimForkTask(t, memberRT, memberDaemon).ID)
		if s := readSnapshot(t, squadMemberTask); str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("squad member = %+v, want dflt via agent_default", s)
		}

		// Routed comment WITH explicit label -> issue_label
		attachPresetLabel(t, issue.ID, "lbl-p")
		labeledCommentTask := seedQueuedIssueTask(t, ctx, projAgent, projRT, issue.ID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'todo', trigger_comment_id = $2 WHERE id = $1`, labeledCommentTask, commentID)
		finishTask(t, claimForkTask(t, projRT, projDaemon).ID)
		if s := readSnapshot(t, labeledCommentTask); str(s.PresetName) != "lbl-p" || str(s.PresetSource) != "issue_label" {
			t.Fatalf("routed comment with label = %+v, want lbl-p via issue_label", s)
		}
	})
}

// AC3: Stale route or reachability after enqueue, missing preset, unknown/incompatible model,
// unknown lab mapping, cross-lab model rejection, and Antigravity same-lab medium tier.
func TestClaimPreset_StaleRouteReachabilityAndAntigravityLabLock(t *testing.T) {
	requireDB(t)
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	cleanupRoutingSettings(t)

	t.Setenv("MULTICA_VOTE_GATE_LABS", `{
		"claude/claude-opus-5-5":"anthropic",
		"antigravity/gemini-4-hydrogen-high":"google",
		"antigravity/gemini-4-hydrogen-medium":"google",
		"antigravity/claude-4.5-sonnet":"anthropic"
	}`)

	stepOwner, _, _ := onlinePresetAgent(t, "stale-owner", "claude", "claude-opus-5-5", "high")
	primary, primaryRT, primaryDaemon := onlinePresetAgent(t, "stale-primary", "antigravity", "gemini-4-hydrogen-high", "")
	fallback, _, _ := onlinePresetAgent(t, "stale-fallback", "antigravity", "gemini-4-hydrogen-high", "")
	other, _, _ := onlinePresetAgent(t, "stale-other", "claude", "claude-opus-5-5", "high")

	addPreset(t, primary, "dflt", presetSpec{isDefault: true})
	addPreset(t, primary, "agy-med", presetSpec{model: sp("gemini-4-hydrogen-medium")})
	addPreset(t, primary, "agy-unmapped", presetSpec{model: sp("gemini-4-hydrogen-unmapped")})
	addPreset(t, primary, "agy-crosslab", presetSpec{model: sp("claude-4.5-sonnet")})

	claudeAgent, claudeRT, claudeDaemon := onlinePresetAgent(t, "stale-claude", "claude", "claude-opus-5-5", "high")
	addPreset(t, claudeAgent, "dflt", presetSpec{thinking: sp("low"), isDefault: true})
	addPreset(t, claudeAgent, "bad-model", presetSpec{model: sp("gpt-6.1-sol")})

	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "agy-med"}, "instructions": "med"},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "missing-preset"}, "instructions": "missing"},
	}
	wf := createTestWorkflowSteps(t, "Stale Route WF "+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "Stale Route Project "+workflowTestSuffix())
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	putRoutingAgent(t, testWorkspaceID, map[string]any{
		"agent_id":          primary,
		"fallback_agent_id": fallback,
		"statuses":          []string{"todo", "blocked"},
	}, nil).Want(http.StatusOK)

	t.Run("antigravity medium tier passes with explicit same-lab mapping and null thinking", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": "agy med", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		claimed := claimForkTask(t, primaryRT, primaryDaemon)
		defer finishTask(t, claimed.ID)
		if claimed.AgentID != primary || claimed.Agent.Model != "gemini-4-hydrogen-medium" || claimed.Agent.ThinkingLevel != "" {
			t.Fatalf("claimed = agent %s model=%q thinking=%q, want %s / gemini-4-hydrogen-medium / empty",
				claimed.AgentID, claimed.Agent.Model, claimed.Agent.ThinkingLevel, primary)
		}
		s := readSnapshot(t, claimed.ID)
		if str(s.PresetName) != "agy-med" || str(s.PresetSource) != "workflow_step" || str(s.Thinking) != "" {
			t.Fatalf("snapshot = %+v, want agy-med via workflow_step with empty thinking", s)
		}
	})

	t.Run("missing preset on routed agent records skip and falls back to default", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": "missing preset", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
		claimed := claimForkTask(t, primaryRT, primaryDaemon)
		defer finishTask(t, claimed.ID)
		s := readSnapshot(t, claimed.ID)
		if str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("snapshot = %+v, want dflt via agent_default", s)
		}
		wantSkip(t, s, "workflow_step", "missing-preset", "unknown_preset")
	})

	t.Run("stale routing config after enqueue keeps step preset for the assigned agent", func(t *testing.T) {
		issue := createIssueForTest(t, map[string]any{"title": "stale route", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		// Re-route todo to `other` after task was queued for `primary`.
		putRoutingAgent(t, testWorkspaceID, map[string]any{
			"agent_id": other,
			"statuses": []string{"todo", "blocked"},
		}, nil).Want(http.StatusOK)

		claimed := claimForkTask(t, primaryRT, primaryDaemon)
		defer finishTask(t, claimed.ID)
		if claimed.AgentID != primary || claimed.Agent.ID != primary {
			t.Fatalf("task agent mutated: %s/%s, want %s", claimed.AgentID, claimed.Agent.ID, primary)
		}
		s := readSnapshot(t, claimed.ID)
		if str(s.PresetName) != "agy-med" || str(s.PresetSource) != "workflow_step" {
			t.Fatalf("stale route snapshot = %+v, want agy-med via workflow_step", s)
		}
	})

	t.Run("stale reachability (primary archived after enqueue) keeps step preset for the assigned agent", func(t *testing.T) {
		putRoutingAgent(t, testWorkspaceID, map[string]any{
			"agent_id":          primary,
			"fallback_agent_id": fallback,
			"statuses":          []string{"todo", "blocked"},
		}, nil).Want(http.StatusOK)
		issue := createIssueForTest(t, map[string]any{"title": "stale reachability", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		// Archive primary after enqueue while fallback stays reachable.
		dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, primary)
		t.Cleanup(func() {
			dbfx.Exec(t, `UPDATE agent SET archived_at = NULL WHERE id = $1`, primary)
		})

		claimed := claimForkTask(t, primaryRT, primaryDaemon)
		defer finishTask(t, claimed.ID)
		if claimed.AgentID != primary || claimed.Agent.ID != primary {
			t.Fatalf("task agent mutated: %s/%s, want %s", claimed.AgentID, claimed.Agent.ID, primary)
		}
		s := readSnapshot(t, claimed.ID)
		if str(s.PresetName) != "agy-med" || str(s.PresetSource) != "workflow_step" {
			t.Fatalf("stale reachability snapshot = %+v, want agy-med via workflow_step", s)
		}
	})

	t.Run("fallback-routed task keeps step preset if primary becomes reachable before claim (CHE-11915)", func(t *testing.T) {
		fallbackRT := ""
		dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, fallback).Scan(&fallbackRT)
		var fallbackDaemon string
		dbfx.QueryRow(t, `SELECT daemon_id FROM agent_runtime WHERE id = $1`, fallbackRT).Scan(&fallbackDaemon)
		addPreset(t, fallback, "dflt", presetSpec{isDefault: true})
		addPreset(t, fallback, "agy-med", presetSpec{model: sp("gemini-4-hydrogen-medium")})

		putRoutingAgent(t, testWorkspaceID, map[string]any{
			"agent_id":          primary,
			"fallback_agent_id": fallback,
			"statuses":          []string{"todo", "blocked"},
		}, nil).Want(http.StatusOK)
		// Primary unreachable at enqueue -> workflow entry routes todo to fallback.
		// Status is the only liveness input (MUL-10946), so unreachable means offline.
		dbfx.Exec(t, `UPDATE agent_runtime SET status = 'offline', last_seen_at = now() - interval '1 hour' WHERE id = $1`, primaryRT)
		t.Cleanup(func() {
			dbfx.Exec(t, `UPDATE agent_runtime SET status = 'online', last_seen_at = now() WHERE id = $1`, primaryRT)
		})
		issue := createIssueForTest(t, map[string]any{"title": "fallback recovery", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)

		// Primary becomes reachable again before fallback claims.
		dbfx.Exec(t, `UPDATE agent_runtime SET status = 'online', last_seen_at = now() WHERE id = $1`, primaryRT)

		claimed := claimForkTask(t, fallbackRT, fallbackDaemon)
		defer finishTask(t, claimed.ID)
		if claimed.AgentID != fallback || claimed.Agent.ID != fallback {
			t.Fatalf("fallback task agent mutated: %s/%s, want %s", claimed.AgentID, claimed.Agent.ID, fallback)
		}
		s := readSnapshot(t, claimed.ID)
		if str(s.PresetName) != "agy-med" || str(s.PresetSource) != "workflow_step" {
			t.Fatalf("fallback recovery snapshot = %+v, want agy-med via workflow_step", s)
		}
	})

	t.Run("identity rule: issue reassigned after enqueue gets no step preset (CHE-11915)", func(t *testing.T) {
		putRoutingAgent(t, testWorkspaceID, map[string]any{
			"agent_id":          primary,
			"fallback_agent_id": fallback,
			"statuses":          []string{"todo", "blocked"},
		}, nil).Want(http.StatusOK)
		issue := createIssueForTest(t, map[string]any{"title": "reassigned", "project_id": projectID, "status": "backlog"})
		updateIssueForTest(t, issue.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issue.ID, other)

		claimed := claimForkTask(t, primaryRT, primaryDaemon)
		defer finishTask(t, claimed.ID)
		if claimed.AgentID != primary {
			t.Fatalf("task agent mutated: %s, want %s", claimed.AgentID, primary)
		}
		s := readSnapshot(t, claimed.ID)
		if str(s.PresetName) != "dflt" || str(s.PresetSource) != "agent_default" {
			t.Fatalf("reassigned snapshot = %+v, want dflt via agent_default", s)
		}
	})

	t.Run("antigravity unmapped model, cross-lab model, and incompatible claude model reject via skip", func(t *testing.T) {
		// Unmapped Antigravity model
		stepsBad := []map[string]any{
			{"status_key": "backlog"},
			{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "agy-unmapped"}, "instructions": "u"},
			{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": stepOwner, "preset": "agy-crosslab"}, "instructions": "c"},
			{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": claudeAgent, "preset": "bad-model"}, "instructions": "m"},
		}
		wfBad := createTestWorkflowSteps(t, "Bad Model WF "+workflowTestSuffix(), stepsBad)
		projBad := createWorkflowTestProject(t, "Bad Model Project "+workflowTestSuffix())
		setProjectWorkflow(t, projBad, map[string]any{"workflow_id": wfBad.ID}).Want(http.StatusOK)
		putRoutingAgent(t, testWorkspaceID, map[string]any{
			"agent_id": primary,
			"statuses": []string{"todo", "blocked"},
		}, nil).Want(http.StatusOK)

		issueU := createIssueForTest(t, map[string]any{"title": "unmapped agy", "project_id": projBad, "status": "backlog"})
		updateIssueForTest(t, issueU.ID, map[string]any{"status": "todo"}).Want(http.StatusOK)
		cu := claimForkTask(t, primaryRT, primaryDaemon)
		finishTask(t, cu.ID)
		su := readSnapshot(t, cu.ID)
		if str(su.PresetSource) != "agent_default" || str(su.Model) != "gemini-4-hydrogen-high" {
			t.Fatalf("unmapped agy snapshot = %+v, want agent_default with base model", su)
		}
		wantSkip(t, su, "workflow_step", "agy-unmapped", "lab")

		issueC := createIssueForTest(t, map[string]any{"title": "cross-lab agy", "project_id": projBad, "status": "backlog"})
		updateIssueForTest(t, issueC.ID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
		cc := claimForkTask(t, primaryRT, primaryDaemon)
		finishTask(t, cc.ID)
		sc := readSnapshot(t, cc.ID)
		if str(sc.PresetSource) != "agent_default" || str(sc.Model) != "gemini-4-hydrogen-high" {
			t.Fatalf("cross-lab agy snapshot = %+v, want agent_default with base model", sc)
		}
		wantSkip(t, sc, "workflow_step", "agy-crosslab", "lab")

		issueM := createIssueForTest(t, map[string]any{"title": "bad model claude", "project_id": projBad, "status": "backlog"})
		updateIssueForTest(t, issueM.ID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
		cm := claimForkTask(t, claudeRT, claudeDaemon)
		finishTask(t, cm.ID)
		sm := readSnapshot(t, cm.ID)
		if str(sm.PresetSource) != "agent_default" || str(sm.Model) != "claude-opus-5-5" {
			t.Fatalf("bad model claude snapshot = %+v, want agent_default with base model", sm)
		}
		wantSkip(t, sm, "workflow_step", "bad-model", "model")
	})
}
