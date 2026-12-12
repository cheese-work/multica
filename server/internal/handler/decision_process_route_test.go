package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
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

// watchDelegations records every decision_delegation:created payload that names the issue.
func watchDelegations(test *testing.T, issueID string) func() []map[string]any {
	var mutex sync.Mutex
	var seen []map[string]any
	testHandler.Bus.Subscribe(protocol.EventDecisionDelegationCreated, func(event events.Event) {
		raw, _ := json.Marshal(event.Payload)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		if payload["issue_id"] != issueID {
			return
		}
		mutex.Lock()
		seen = append(seen, payload)
		mutex.Unlock()
	})
	return func() []map[string]any {
		mutex.Lock()
		defer mutex.Unlock()
		return append([]map[string]any(nil), seen...)
	}
}

func TestProcessAskRoutesToLeader(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	leaderID := createHandlerTestAgent(test, "Process leader", []byte("[]"))
	dbfx.Cleanup(test, `DELETE FROM decision_delegation WHERE issue_id = $1`, fixture.issueID)
	// block would refuse a reversible ask; route must win over it.
	setReversibleAskGuard(test, "block")
	setProcessRouting(test, "route", leaderID)
	delegations := watchDelegations(test, fixture.issueID)

	var routed decisionDelegationResponse
	testutil.Call(test, testHandler.RequestDecision, fixture.classRequest("reversible")).Want(http.StatusOK).JSON(&routed)
	// The event lets an open Decisions view refresh: the routed comment carries no decision id.
	if sent := delegations(); len(sent) != 1 || sent[0]["delegation_id"] != uuidToString(routed.Delegation.ID) {
		test.Fatalf("decision_delegation:created events = %+v, want exactly one for %s", sent, uuidToString(routed.Delegation.ID))
	}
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
	if sent := delegations(); len(sent) != 1 {
		test.Fatalf("a replay published an event: %+v", sent)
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

// Mode off and warn keep today's card for a person.
func TestProcessAskRouteOffAndWarnKeepTheCard(test *testing.T) {
	for _, mode := range []string{"off", "warn"} {
		test.Run(mode, func(test *testing.T) {
			fixture := newRequestCoreFixture(test, false)
			setProcessRouting(test, mode, createHandlerTestAgent(test, "Leader "+mode, []byte("[]")))
			testutil.Call(test, testHandler.RequestDecision, fixture.classRequest("reversible")).Want(http.StatusCreated)
			fixture.assertCounts(test, 1)
			if n := delegationCount(test, fixture.issueID); n != 0 {
				test.Fatalf("delegations = %d, want 0", n)
			}
		})
	}
}

// In route mode a reversible ask never becomes a person's card: when the leader
// cannot take it the ask is refused with a safe error, with no card, comment,
// run or delegation, so the asking agent decides under CHE-584 itself.
func TestProcessAskRouteFailsClosedWhenTheLeaderCannotTakeIt(test *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, fixture requestCoreFixture)
	}{
		{"leader is the asker", func(t *testing.T, fixture requestCoreFixture) { setProcessRouting(t, "route", fixture.agentID) }},
		{"leader archived", func(t *testing.T, fixture requestCoreFixture) {
			leader := createHandlerTestAgent(t, "Leader archived", []byte("[]"))
			dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, leader)
			setProcessRouting(t, "route", leader)
		}},
		{"leader without a runtime", func(t *testing.T, fixture requestCoreFixture) {
			leader := createHandlerTestAgent(t, "Leader no runtime", []byte("[]"))
			dbfx.Exec(t, `UPDATE agent SET runtime_id = NULL WHERE id = $1`, leader)
			setProcessRouting(t, "route", leader)
		}},
		{"leader id missing", func(t *testing.T, fixture requestCoreFixture) { setProcessRouting(t, "route", "") }},
		{"leader id malformed", func(t *testing.T, fixture requestCoreFixture) { setProcessRouting(t, "route", "not-a-uuid") }},
		{"leader unknown", func(t *testing.T, fixture requestCoreFixture) {
			setProcessRouting(t, "route", "11111111-1111-4111-8111-111111111111")
		}},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newRequestCoreFixture(test, false)
			tc.setup(test, fixture)
			commentsBefore := dbfx.Count(test, `SELECT count(*) FROM comment WHERE issue_id = $1`, fixture.issueID)
			testutil.Call(test, testHandler.RequestDecision, fixture.classRequest("reversible")).Want(http.StatusUnprocessableEntity)
			fixture.assertCounts(test, 0)
			if n := delegationCount(test, fixture.issueID); n != 0 {
				test.Fatalf("delegations = %d, want 0", n)
			}
			if n := dbfx.Count(test, `SELECT count(*) FROM comment WHERE issue_id = $1`, fixture.issueID); n != commentsBefore {
				test.Fatalf("comments %d -> %d: a refused ask wrote a comment", commentsBefore, n)
			}
		})
	}
}

// An ask sent from the agent's DM is routed too: a reversible question needs no
// person wherever it is asked, and the DM lane gets no card.
func TestProcessAskRoutesFromADMLane(test *testing.T) {
	fixture := newDMDecisionFixture(test)
	leaderID := createHandlerTestAgent(test, "Process leader dm", []byte("[]"))
	dbfx.Cleanup(test, `DELETE FROM decision_delegation WHERE issue_id = $1`, fixture.issueID)
	setProcessRouting(test, "route", leaderID)
	var routed decisionDelegationResponse
	testutil.Call(test, testHandler.RequestDecision, fixture.request(fixture.dmBody())).Want(http.StatusOK).JSON(&routed)
	if routed.Routed != "leader" || routed.LeaderAgentID != leaderID {
		test.Fatalf("routed = %+v", routed)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, fixture.issueID); n != 0 {
		test.Fatalf("requests = %d, want 0", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1 AND message_kind = 'decision_request'`, fixture.sessionID); n != 0 {
		test.Fatalf("cards in the DM = %d, want 0", n)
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

func listDelegatedPage(t *testing.T, query string) []delegatedDecisionResponse {
	t.Helper()
	list := httptest.NewRequest(http.MethodGet, "/api/decisions/delegated"+query, nil)
	list.Header.Set("X-User-ID", testUserID)
	list = withChatTestWorkspaceCtx(t, list)
	var page []delegatedDecisionResponse
	testutil.Call(t, testHandler.ListDecisionDelegations, list).Want(http.StatusOK).JSON(&page)
	return page
}

// The list pages past one screen by the last row's (created_at, id), newest first,
// and the open-decision counts report the last 7 days so the view stays reachable
// with no human card open.
func TestDecisionDelegationsPageAndCount(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	leaderID := createHandlerTestAgent(test, "Process leader page", []byte("[]"))
	dbfx.Cleanup(test, `DELETE FROM decision_delegation WHERE issue_id = $1`, fixture.issueID)
	// Three rows, two of them at the same instant (the id breaks the tie).
	for index, offset := range []string{"2 days", "2 days", "0 days"} {
		dbfx.Exec(test, `INSERT INTO decision_delegation (id, workspace_id, issue_id, asking_agent_id, leader_agent_id, escalation_class, ask, fingerprint, comment_id, created_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, 'reversible', $5, $6, gen_random_uuid(), '2026-12-01T00:00:00Z'::timestamptz + $7::interval)`,
			testWorkspaceID, fixture.issueID, fixture.agentID, leaderID, "ask", "fp-"+string(rune('a'+index)), offset)
	}
	var all []delegatedDecisionResponse
	for _, row := range listDelegatedPage(test, "?limit=100") {
		if row.IssueID == fixture.issueID {
			all = append(all, row)
		}
	}
	if len(all) != 3 {
		test.Fatalf("rows = %d, want 3", len(all))
	}
	// Walk the issue's rows two at a time through the cursor.
	var seen []string
	query := "?limit=2"
	for guard := 0; guard < 10; guard++ {
		page := listDelegatedPage(test, query)
		if len(page) == 0 {
			break
		}
		for _, row := range page {
			if row.IssueID == fixture.issueID {
				seen = append(seen, row.ID)
			}
		}
		last := page[len(page)-1]
		query = "?limit=2&before=" + url.QueryEscape(last.CreatedAt) + "&before_id=" + last.ID
	}
	if len(seen) != 3 || seen[0] != all[0].ID || seen[1] != all[1].ID || seen[2] != all[2].ID {
		test.Fatalf("paged ids = %v, want %v in order, each once", seen, []string{all[0].ID, all[1].ID, all[2].ID})
	}
	bad := httptest.NewRequest(http.MethodGet, "/api/decisions/delegated?limit=101", nil)
	bad.Header.Set("X-User-ID", testUserID)
	testutil.Call(test, testHandler.ListDecisionDelegations, withChatTestWorkspaceCtx(test, bad)).Want(http.StatusBadRequest)
}

// The cursor keeps the ordering key: rows in one second with different
// fractional parts must each appear once when paged one at a time.
func TestDecisionDelegationsPageKeepsFractionalSeconds(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	leaderID := createHandlerTestAgent(test, "Process leader fraction", []byte("[]"))
	dbfx.Cleanup(test, `DELETE FROM decision_delegation WHERE issue_id = $1`, fixture.issueID)
	for index, stamp := range []string{"2026-12-01T00:00:00.900000Z", "2026-12-01T00:00:00.800000Z", "2026-12-01T00:00:00.700000Z"} {
		dbfx.Exec(test, `INSERT INTO decision_delegation (id, workspace_id, issue_id, asking_agent_id, leader_agent_id, escalation_class, ask, fingerprint, comment_id, created_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, 'reversible', 'ask', $5, gen_random_uuid(), $6::timestamptz)`,
			testWorkspaceID, fixture.issueID, fixture.agentID, leaderID, "frac-"+string(rune('a'+index)), stamp)
	}
	var seen []string
	query := "?limit=1"
	for guard := 0; guard < 500; guard++ {
		page := listDelegatedPage(test, query)
		if len(page) == 0 {
			break
		}
		if page[0].IssueID == fixture.issueID {
			seen = append(seen, page[0].CreatedAt)
		}
		query = "?limit=1&before=" + url.QueryEscape(page[0].CreatedAt) + "&before_id=" + page[0].ID
	}
	want := []string{"2026-12-01T00:00:00.9Z", "2026-12-01T00:00:00.8Z", "2026-12-01T00:00:00.7Z"}
	if len(seen) != 3 || seen[0] != want[0] || seen[1] != want[1] || seen[2] != want[2] {
		test.Fatalf("paged created_at = %v, want %v", seen, want)
	}
}

func TestOpenDecisionCountsReportRecentDelegations(test *testing.T) {
	fixture := newRequestCoreFixture(test, false)
	leaderID := createHandlerTestAgent(test, "Process leader count", []byte("[]"))
	dbfx.Cleanup(test, `DELETE FROM decision_delegation WHERE issue_id = $1`, fixture.issueID)
	read := func() int32 {
		request := httptest.NewRequest(http.MethodGet, "/api/decisions/open/counts", nil)
		request.Header.Set("X-User-ID", testUserID)
		var counts openDecisionCountsResponse
		testutil.Call(test, testHandler.CountOpenDecisions, withChatTestWorkspaceCtx(test, request)).Want(http.StatusOK).JSON(&counts)
		return counts.Delegated
	}
	before := read()
	for index, age := range []string{"1 hour", "30 days"} {
		dbfx.Exec(test, `INSERT INTO decision_delegation (id, workspace_id, issue_id, asking_agent_id, leader_agent_id, escalation_class, ask, fingerprint, comment_id, created_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, 'reversible', 'ask', $5, gen_random_uuid(), clock_timestamp() - $6::interval)`,
			testWorkspaceID, fixture.issueID, fixture.agentID, leaderID, "count-"+string(rune('a'+index)), age)
	}
	if after := read(); after != before+1 {
		test.Fatalf("delegated = %d, want %d: only the row of the last 7 days counts", after, before+1)
	}
}
