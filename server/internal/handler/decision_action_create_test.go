package handler

import (
	"net/http"
	"testing"
)

func newPendingCreate(t *testing.T, name string) pendingAction {
	return newPendingCreateWithParams(t, name, nil)
}

func newPendingCreateWithParams(t *testing.T, name string, extra map[string]any) pendingAction {
	t.Helper()
	fixture := newActionFixture(t)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, fixture.agentID).Scan(&runtimeID)
	var created actionResponse
	params := map[string]any{"name": name, "runtime_id": runtimeID, "instructions": "proposed instructions", "model": "gpt-test"}
	for key, value := range extra {
		params[key] = value
	}
	fixture.respond(t, fixture.withAction(map[string]any{
		"type": "agent.create", "version": 1,
		"params": params,
	}), http.StatusCreated, &created)
	if created.Action == nil || created.Action.ActionType != "agent.create" {
		t.Fatalf("created action = %+v", created.Action)
	}
	dbfx.Cleanup(t, `DELETE FROM decision_answer WHERE decision_request_id = $1`, created.ID)
	dbfx.Cleanup(t, `DELETE FROM agent WHERE name = $1`, name)
	placeDecisionHuman(t, fixture.issueID, fixture.humanID, "member", true)
	return pendingAction{fixture, created.ID, created.Action.ID}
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
	decodeJSON(t, action.approve(t, withVerifier(acceptingVerifier), action.claim(t, nil), http.StatusOK), &out)
	if n := dbfx.Count(t, `SELECT count(*) FROM agent WHERE name = $1`, name); n != 1 {
		t.Fatalf("replay created %d agents, want one", n)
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
