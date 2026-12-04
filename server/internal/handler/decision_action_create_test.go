package handler

import (
	"net/http"
	"testing"
)

func newPendingCreate(t *testing.T, name string) pendingAction {
	t.Helper()
	fixture := newActionFixture(t)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, fixture.agentID).Scan(&runtimeID)
	var created actionResponse
	fixture.respond(t, fixture.withAction(map[string]any{
		"type": "agent.create", "version": 1,
		"params": map[string]any{"name": name, "runtime_id": runtimeID, "instructions": "proposed instructions", "model": "gpt-test"},
	}), http.StatusCreated, &created)
	if created.Action == nil || created.Action.ActionType != "agent.create" {
		t.Fatalf("created action = %+v", created.Action)
	}
	dbfx.Cleanup(t, `DELETE FROM decision_answer WHERE decision_request_id = $1`, created.ID)
	dbfx.Cleanup(t, `DELETE FROM agent WHERE name = $1`, name)
	placeDecisionHuman(t, fixture.issueID, fixture.humanID, "member", true)
	return pendingAction{fixture, created.ID, created.Action.ID}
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
