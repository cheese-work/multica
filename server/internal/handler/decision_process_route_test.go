package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12195: a reversible (process) ask routes to the leader agent and never
// opens a person's card; the five CHE-584 classes keep their human card.

func setProcessRouting(t *testing.T, mode, leaderID string) {
	t.Helper()
	value, _ := json.Marshal(map[string]string{"mode": mode, "leader_agent_id": leaderID})
	if _, err := testPool.Exec(context.Background(),
		`UPDATE workspace SET settings = jsonb_set(COALESCE(settings, '{}'), '{decision_process_routing}', $1::jsonb) WHERE id = $2`,
		string(value), testWorkspaceID); err != nil {
		t.Fatalf("set routing: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings = settings - 'decision_process_routing' WHERE id = $1`, testWorkspaceID)
	})
}

func (fixture requestCoreFixture) classRequest(class string) *http.Request {
	request := newRequest(http.MethodPost, "/api/decisions", map[string]any{
		"issue_id": fixture.issueID, "session_id": fixture.sessionID,
		"ask": fixture.structuredAsk(), "escalation_class": class,
	})
	request.Header.Set("X-Actor-Source", "task_token")
	request.Header.Set("X-Agent-ID", fixture.agentID)
	request.Header.Set("X-Task-ID", fixture.taskID)
	return request
}

func delegationCount(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM decision_delegation WHERE issue_id = $1`, issueID)
}

func TestProcessAskRoutesToLeader(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	leaderID := createHandlerTestAgent(test, "Process leader", []byte("[]"))
	dbfx.Cleanup(test, `DELETE FROM decision_delegation WHERE issue_id = $1`, fixture.issueID)
	// block would refuse a reversible ask; route must win over it.
	setReversibleAskGuard(test, "block")
	setProcessRouting(test, "route", leaderID)

	var routed decisionDelegationResponse
	testutil.Call(test, testHandler.RequestDecision, fixture.classRequest("reversible")).Want(http.StatusOK).JSON(&routed)
	if routed.Routed != "leader" || routed.LeaderAgentID != leaderID || routed.Replayed {
		test.Fatalf("routed = %+v", routed)
	}
	fixture.assertCounts(test, 0) // no decision_request, no ask comment, no ping
	if n := delegationCount(test, fixture.issueID); n != 1 {
		test.Fatalf("delegations = %d, want 1", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM comment WHERE issue_id = $1 AND id = $2 AND content LIKE '%mention://agent/' || $3 || '%'`, fixture.issueID, routed.CommentID, leaderID); n != 1 {
		test.Fatalf("delegating comment does not mention the leader")
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status IN ('queued','running','dispatched')`, fixture.issueID, leaderID); n != 1 {
		test.Fatalf("leader runs = %d, want 1", n)
	}

	// A retry of the same ask in the same task is the same delegation.
	var replay decisionDelegationResponse
	testutil.Call(test, testHandler.RequestDecision, fixture.classRequest("reversible")).Want(http.StatusOK).JSON(&replay)
	if !replay.Replayed || replay.Delegation.ID != routed.Delegation.ID {
		test.Fatalf("replay = %+v", replay)
	}
	if n := delegationCount(test, fixture.issueID); n != 1 {
		test.Fatalf("delegations after retry = %d, want 1", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status IN ('queued','running','dispatched')`, fixture.issueID, leaderID); n != 1 {
		test.Fatalf("leader runs after retry = %d, want 1", n)
	}
}

func TestProcessAskRouteKeepsCHE584ClassesWithAPerson(test *testing.T) {
	for _, class := range []string{"spend", "deploy", "publish", "irreversible", "product_direction"} {
		test.Run(class, func(test *testing.T) {
			fixture := newRequestCoreFixture(test, false)
			leaderID := createHandlerTestAgent(test, "Process leader "+class, []byte("[]"))
			setProcessRouting(test, "route", leaderID)
			var body map[string]any
			testutil.Call(test, testHandler.RequestDecision, fixture.classRequest(class)).Want(http.StatusCreated).JSON(&body)
			if _, routed := body["routed"]; routed {
				test.Fatalf("%s ask was routed: %v", class, body)
			}
			fixture.assertCounts(test, 1)
			if n := delegationCount(test, fixture.issueID); n != 0 {
				test.Fatalf("delegations = %d, want 0", n)
			}
		})
	}
}

func TestProcessAskRouteFallsBackToPerson(test *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, fixture requestCoreFixture)
	}{
		{"off", func(t *testing.T, fixture requestCoreFixture) {
			setProcessRouting(t, "off", createHandlerTestAgent(t, "Leader off", []byte("[]")))
		}},
		{"warn", func(t *testing.T, fixture requestCoreFixture) {
			setProcessRouting(t, "warn", createHandlerTestAgent(t, "Leader warn", []byte("[]")))
		}},
		{"leader is the asker", func(t *testing.T, fixture requestCoreFixture) {
			setProcessRouting(t, "route", fixture.agentID)
		}},
		{"leader archived", func(t *testing.T, fixture requestCoreFixture) {
			leader := createHandlerTestAgent(t, "Leader archived", []byte("[]"))
			dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, leader)
			setProcessRouting(t, "route", leader)
		}},
		{"leader unknown", func(t *testing.T, fixture requestCoreFixture) {
			setProcessRouting(t, "route", "11111111-1111-4111-8111-111111111111")
		}},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newRequestCoreFixture(test, false)
			tc.setup(test, fixture)
			testutil.Call(test, testHandler.RequestDecision, fixture.classRequest("reversible")).Want(http.StatusCreated)
			fixture.assertCounts(test, 1)
			if n := delegationCount(test, fixture.issueID); n != 0 {
				test.Fatalf("delegations = %d, want 0", n)
			}
		})
	}
}

func TestProcessAskRouteLeavesDiscoveryBriefWithAPerson(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	leaderID := createHandlerTestAgent(test, "Leader brief", []byte("[]"))
	setProcessRouting(test, "route", leaderID)
	setIssueWorkflowByName(test, fixture.issueID, "Plan (gstack)")
	ask := briefOptions(fixture.structuredAsk())
	ask.Subject = "discovery_brief"
	testutil.Call(test, testHandler.RequestDecision, fixture.artifactRequest(ask)).Want(http.StatusCreated)
	fixture.assertCounts(test, 1)
	if delegationCount(test, fixture.issueID) != 0 {
		test.Fatal("brief was delegated")
	}
}

func TestListDecisionDelegations(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	leaderID := createHandlerTestAgent(test, "Process leader list", []byte("[]"))
	dbfx.Cleanup(test, `DELETE FROM decision_delegation WHERE issue_id = $1`, fixture.issueID)
	setProcessRouting(test, "route", leaderID)
	testutil.Call(test, testHandler.RequestDecision, fixture.classRequest("reversible")).Want(http.StatusOK)

	var listed []delegatedDecisionResponse
	list := httptest.NewRequest(http.MethodGet, "/api/decisions/delegated", nil)
	list.Header.Set("X-User-ID", testUserID)
	list = withChatTestWorkspaceCtx(test, list)
	testutil.Call(test, testHandler.ListDecisionDelegations, list).Want(http.StatusOK).JSON(&listed)
	var found *delegatedDecisionResponse
	for index := range listed {
		if listed[index].IssueID == fixture.issueID {
			found = &listed[index]
		}
	}
	if found == nil || found.LeaderAgentID != leaderID || found.AskingAgentID != fixture.agentID || found.EscalationClass != "reversible" || found.IssueIdentifier == "" || found.Ask == "" {
		test.Fatalf("delegated list = %+v", listed)
	}
}
