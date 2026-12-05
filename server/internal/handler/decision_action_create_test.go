package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/entitlement"
)

func TestPendingCreateRestoresRuntimeOwnership(t *testing.T) {
	runtimeID := handlerTestRuntimeID(t)
	var ownerBefore, visibilityBefore string
	if err := testPool.QueryRow(t.Context(), `SELECT owner_id::text, visibility FROM agent_runtime WHERE id = $1`, runtimeID).Scan(&ownerBefore, &visibilityBefore); err != nil {
		t.Fatal(err)
	}
	t.Run("create", func(t *testing.T) { newPendingCreate(t, "runtime ownership cleanup test") })
	var ownerAfter, visibilityAfter string
	if err := testPool.QueryRow(t.Context(), `SELECT owner_id::text, visibility FROM agent_runtime WHERE id = $1`, runtimeID).Scan(&ownerAfter, &visibilityAfter); err != nil {
		t.Fatal(err)
	}
	if ownerAfter != ownerBefore || visibilityAfter != visibilityBefore {
		t.Fatalf("runtime owner/visibility = %q/%q, want %q/%q", ownerAfter, visibilityAfter, ownerBefore, visibilityBefore)
	}
}

func newPendingCreate(t *testing.T, name string) pendingAction {
	return newPendingCreateConfigured(t, name, nil, nil)
}

func newPendingCreateWithParams(t *testing.T, name string, extra map[string]any) pendingAction {
	return newPendingCreateConfigured(t, name, extra, nil)
}

func newPendingCreateConfigured(t *testing.T, name string, extra map[string]any, slots []map[string]any) pendingAction {
	t.Helper()
	fixture := newActionFixture(t)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, fixture.agentID).Scan(&runtimeID)
	var ownerID *string
	var visibility string
	if err := testPool.QueryRow(t.Context(), `SELECT owner_id::text, visibility FROM agent_runtime WHERE id = $1`, runtimeID).Scan(&ownerID, &visibility); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := testPool.Exec(context.Background(), `UPDATE agent_runtime SET owner_id = $1, visibility = $2 WHERE id = $3`, ownerID, visibility, runtimeID); err != nil {
			t.Errorf("restore runtime ownership: %v", err)
		}
	})
	// Agent creation requires current consent from the machine owner. Make the
	// fixture runtime explicitly owned by the human who approves this proposal.
	dbfx.Exec(t, `UPDATE agent_runtime SET owner_id = $1, visibility = 'private' WHERE id = $2`, fixture.humanID, runtimeID)
	var created actionResponse
	params := map[string]any{"name": name, "runtime_id": runtimeID, "instructions": "proposed instructions", "model": "gpt-test"}
	for key, value := range extra {
		params[key] = value
	}
	request := map[string]any{
		"type": "agent.create", "version": 1,
		"params": params,
	}
	if slots != nil {
		request["secret_slots"] = slots
	}
	fixture.respond(t, fixture.withAction(request), http.StatusCreated, &created)
	if created.Action == nil || created.Action.ActionType != "agent.create" {
		t.Fatalf("created action = %+v", created.Action)
	}
	dbfx.Cleanup(t, `DELETE FROM decision_answer WHERE decision_request_id = $1`, created.ID)
	dbfx.Cleanup(t, `DELETE FROM agent WHERE name = $1`, name)
	placeDecisionHuman(t, fixture.issueID, fixture.humanID, "owner", true)
	return pendingAction{fixture, created.ID, created.Action.ID}
}

func TestApproveAgentCreateAppliesSecretCustomEnvSlot(t *testing.T) {
	name := "che10668 secret env create"
	action := newPendingCreateConfigured(t, name, nil, []map[string]any{
		{"slot": "API_KEY", "target": map[string]any{"create_agent": true, "field": "custom_env", "env_key": "API_KEY"}},
		{"slot": "runtime_config", "target": map[string]any{"create_agent": true, "field": "runtime_config"}},
		{"slot": "mcp_config", "target": map[string]any{"create_agent": true, "field": "mcp_config"}},
	})
	var out decisionActionResponse
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), action.claim(t, map[string]string{
		"API_KEY": "secret-value", "runtime_config": `{"gateway":{"token":"runtime-secret"}}`,
		"mcp_config": `{"servers":{"private":{"token":"mcp-secret"}}}`,
	}), http.StatusOK), &out)
	if out.State != "executed" {
		t.Fatalf("response state = %s", out.State)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name=$1 AND custom_env->>'API_KEY'='secret-value'`, name); n != 1 {
		t.Fatalf("created agent secret env rows = %d, want one", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_action WHERE id=$1 AND params::text NOT LIKE '%secret-value%'`, action.actionID); n != 1 {
		t.Fatal("secret value was persisted in decision params")
	}
	var runtimeConfig, mcpConfig string
	if err := testPool.QueryRow(context.Background(), `SELECT runtime_config::text, mcp_config::text FROM agent WHERE name=$1`, name).Scan(&runtimeConfig, &mcpConfig); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(runtimeConfig, "runtime-secret") || !strings.Contains(mcpConfig, "mcp-secret") {
		t.Fatalf("approved config secrets were not applied: runtime=%s mcp=%s", runtimeConfig, mcpConfig)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_action WHERE id=$1 AND params::text NOT LIKE '%runtime-secret%' AND params::text NOT LIKE '%mcp-secret%'`, action.actionID); n != 1 {
		t.Fatal("secret config values were persisted in decision params")
	}
}

func TestApproveAgentCreateAppliesInvocationPermissions(t *testing.T) {
	name := "che10668 permission create"
	action := newPendingCreateWithParams(t, name, map[string]any{
		"permission_mode":    "public_to",
		"invocation_targets": []map[string]any{{"target_type": "workspace", "target_id": nil}},
	})
	var out decisionActionResponse
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), action.claim(t, nil), http.StatusOK), &out)
	if out.State != "executed" {
		t.Fatalf("response state = %s", out.State)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_invocation_target t JOIN agent a ON a.id=t.agent_id WHERE a.name=$1 AND a.permission_mode='public_to' AND t.target_type='workspace' AND t.target_id=a.workspace_id`, name); n != 1 {
		t.Fatalf("created agent invocation target rows = %d, want workspace target", n)
	}
}

func TestApproveAgentCreateRefusesMemberTargetsWithoutFeature(t *testing.T) {
	memberID := createPermissionTestMember(t, "che10668-feature-target")
	usePaidFeatureOn(t, testHandler, entitlement.FeatureAgentInvocationMembers, enforced())
	name := "che10668 gated member create"
	action := newPendingCreateWithParams(t, name, map[string]any{
		"permission_mode":    "public_to",
		"invocation_targets": []map[string]any{{"target_type": "member", "target_id": memberID}},
	})
	var out decisionActionResponse
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), action.claim(t, nil), http.StatusOK), &out)
	if out.State != "failed" {
		t.Fatalf("response state = %s, want failed", out.State)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name=$1`, name); n != 0 {
		t.Fatalf("feature-refused create wrote %d agents", n)
	}
}

func TestApproveAgentCreateDoesNotApplyComposioAllowlistWhenDisabled(t *testing.T) {
	if testHandler.composioMCPAppsEnabled(context.Background()) {
		t.Skip("Composio MCP apps feature is enabled")
	}
	name := "che10668 composio disabled create"
	action := newPendingCreateWithParams(t, name, map[string]any{"composio_toolkit_allowlist": []string{"GITHUB"}})
	var out decisionActionOutcome
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), action.claim(t, nil), http.StatusOK), &out)
	if out.State != "executed" {
		t.Fatalf("response state = %s (%s: %s), want executed", out.State, out.ErrorCode, out.ErrorMessage)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name=$1 AND COALESCE(array_length(composio_toolkit_allowlist, 1), 0) = 0`, name); n != 1 {
		t.Fatalf("disabled Composio allowlist was applied: matching agents=%d", n)
	}
}

func TestAgentCreateProposalRejectsForeignSkill(t *testing.T) {
	ctx := context.Background()
	fixture := newActionFixture(t)
	var foreignWorkspace, foreignSkill string
	if err := testPool.QueryRow(ctx, `INSERT INTO workspace (name, slug, description, issue_prefix) VALUES ('Create Foreign Skill', 'create-foreign-skill', '', 'CFS') RETURNING id`).Scan(&foreignWorkspace); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testPool.Exec(ctx, `DELETE FROM workspace WHERE id=$1`, foreignWorkspace) })
	if err := testPool.QueryRow(ctx, `INSERT INTO skill (workspace_id, name) VALUES ($1, 'foreign') RETURNING id`, foreignWorkspace).Scan(&foreignSkill); err != nil {
		t.Fatal(err)
	}
	name := "che10668 foreign skill create"
	body := fixture.withAction(map[string]any{
		"type": "agent.create", "version": 1,
		"params": map[string]any{"name": name, "runtime_id": testRuntimeID, "skill_ids": []string{foreignSkill}},
	})
	fixture.respond(t, body, http.StatusForbidden, nil)
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name=$1`, name); n != 0 {
		t.Fatalf("foreign skill proposal created %d agents", n)
	}
}

func TestApproveAgentCreateExecutesOnceAndPreservesDecisionRecord(t *testing.T) {
	name := "che10668 approved create"
	action := newPendingCreate(t, name)
	var out decisionActionResponse
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), action.claim(t, nil), http.StatusOK), &out)
	if out.State != "executed" {
		t.Fatalf("response state = %s", out.State)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name = $1 AND owner_id = $2 AND instructions = 'proposed instructions' AND model = 'gpt-test'`, name, action.humanID); n != 1 {
		t.Fatalf("approved create rows = %d, want one agent owned by the approver with the proposed fields", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_action WHERE id = $1 AND action_type = 'agent.create' AND created_at IS NOT NULL AND approved_at IS NOT NULL AND executed_at IS NOT NULL AND result->>'agent_id' IS NOT NULL`, action.actionID); n != 1 {
		t.Fatal("decision action lost its type, timestamps or created-agent result")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM system1_observation WHERE kind = 'decision' AND subject_id = $1 AND answered_at IS NOT NULL`, action.requestID); n != 1 {
		t.Fatal("decision observation lost answered_at")
	}
	action.approve(t, withVerifier(acceptingVerifier), action.claim(t, nil), http.StatusConflict)
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name = $1`, name); n != 1 {
		t.Fatalf("replay created %d agents, want one", n)
	}
}

func TestApproveAgentCreateAcceptsTheDigestShownOnItsCard(t *testing.T) {
	name := "che10668 preview digest create"
	action := newPendingCreate(t, name)
	card := action.cardAction(t)
	if card.Preview == nil || card.Preview.SHA256 == "" {
		t.Fatalf("agent create card has no preview digest: %+v", card)
	}
	claim := action.claim(t, nil)
	claim["preview_sha256"] = card.Preview.SHA256
	var out decisionActionResponse
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), claim, http.StatusOK), &out)
	if out.State != "executed" {
		t.Fatalf("response state = %s", out.State)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name = $1`, name); n != 1 {
		t.Fatalf("approved create rows = %d, want one", n)
	}
}

func TestApproveAgentCreateWithTakenNameEndsStaleBase(t *testing.T) {
	action := newPendingCreate(t, "che10668 stale create")
	dbfx.Exec(t, `INSERT INTO agent (workspace_id, name, runtime_mode, runtime_id, owner_id) SELECT workspace_id, 'che10668 stale create', runtime_mode, runtime_id, owner_id FROM agent WHERE id = $1`, action.agentID)
	var out decisionActionResponse
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), action.claim(t, nil), http.StatusOK), &out)
	if out.State != "failed" {
		t.Fatalf("response state = %s, want failed", out.State)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_action WHERE id = $1 AND state = 'failed' AND error_code = 'stale_base'`, action.actionID); n != 1 {
		t.Fatal("name conflict did not end as stale_base")
	}
}

func TestRejectedAgentCreateCreatesNothing(t *testing.T) {
	action := newPendingCreate(t, "che10668 rejected create")
	action.reject(t, testHandler, http.StatusOK)
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name = 'che10668 rejected create'`); n != 0 {
		t.Fatalf("rejected request created %d agents", n)
	}
}

func TestCancelledAgentCreateCreatesNothing(t *testing.T) {
	action := newPendingCreate(t, "che10668 cancelled create")
	dbfx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, action.issueID)
	action.runLifecycle(t)
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name = 'che10668 cancelled create'`); n != 0 {
		t.Fatalf("cancelled request created %d agents", n)
	}
}

func TestExpiredAgentCreateCreatesNothing(t *testing.T) {
	action := newPendingCreate(t, "che10668 expired create")
	dbfx.Exec(t, `UPDATE decision_action SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, action.actionID)
	action.runLifecycle(t)
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name = 'che10668 expired create'`); n != 0 {
		t.Fatalf("expired request created %d agents", n)
	}
}
