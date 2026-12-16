package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// The recurring decider job has no agent task. It settles a card with a PAT that
// carries decisions:jev_answer and belongs to the workspace owner. These tests
// pin that the PAT acts as the registered agent only, and that every Jev gate
// still applies to it.

func (f jevCardFixture) postJevAnswerWithPAT(t *testing.T, caller feedCaller, body string, mutate func(*http.Request)) *testutil.Response {
	t.Helper()
	req := caller.request(t, http.MethodPost, "/api/decisions/"+f.decisionID()+"/jev-answer", body)
	req = withURLParam(req, "id", f.decisionID())
	if mutate != nil {
		mutate(req)
	}
	return testutil.Call(t, testHandler.JevAnswerDecisionRequest, req)
}

var jevService = feedCaller{source: "pat", scopes: []string{DecisionJevAnswerScope}, owner: true}

const jevBody = `{"option":"Option B","confidence":0.85}`

func TestJevAnswerServicePATSettlesAsRegisteredAgent(t *testing.T) {
	resetDecisionLease(t)
	f := newJevCardFixture(t)

	// The PAT names no agent: headers claiming another agent or task are ignored.
	resp := f.postJevAnswerWithPAT(t, jevService, jevBody, func(r *http.Request) {
		r.Header.Set("X-Agent-ID", fEmptyUUID())
		r.Header.Set("X-Task-ID", fEmptyUUID())
	})
	resp.Want(http.StatusCreated)
	var comment struct {
		Content string `json:"content"`
	}
	resp.JSON(&comment)
	if !strings.Contains(comment.Content, "> Chose: Option B ("+agentDecisionDeciderJev+", confidence 0.85)") {
		t.Fatalf("quote comment format mismatch: %q", comment.Content)
	}

	var authorType, authorID, source, snapshot, status string
	var userNull, taskNull bool
	dbfx.QueryRow(t, `SELECT c.author_type, c.author_id::text, a.answer_source, a.content_snapshot, r.status, a.answered_by_user_id IS NULL, a.answered_by_task_id IS NULL
		FROM decision_request r JOIN decision_answer a ON a.decision_request_id = r.id
		JOIN comment c ON c.id = a.issue_comment_id WHERE r.id = $1`, f.decisionID()).
		Scan(&authorType, &authorID, &source, &snapshot, &status, &userNull, &taskNull)
	if authorType != "agent" || authorID != f.jevAgentID || source != "jev" || snapshot != "Option B" || status != "answered" || !userNull || !taskNull {
		t.Fatalf("stored answer: author=%s/%s source=%s snapshot=%q status=%s userNull=%v taskNull=%v, want the registered agent, source jev, no user, no task",
			authorType, authorID, source, snapshot, status, userNull, taskNull)
	}

	// The chat note records how the call came in: a PAT, never a task token.
	var sentVia string
	dbfx.QueryRow(t, `SELECT m.sent_via FROM chat_message m JOIN decision_answer a ON a.id = m.decision_answer_id WHERE a.decision_request_id = $1`, f.decisionID()).Scan(&sentVia)
	if sentVia != "pat" {
		t.Fatalf("chat note sent_via = %q, want pat", sentVia)
	}

	again := f.postJevAnswerWithPAT(t, jevService, jevBody, nil)
	if again.Code != http.StatusConflict || again.Map()["code"] != jevAnswerRefusedCode {
		t.Fatalf("second answer = %d %s, want a permanent 409 refusal", again.Code, again.Body.String())
	}
}

func TestJevAnswerServicePATRefusals(t *testing.T) {
	cases := []struct {
		name   string
		caller feedCaller
		setup  func(t *testing.T, f jevCardFixture)
		body   string
	}{
		{name: "no scope", caller: feedCaller{source: "pat", owner: true}, body: jevBody},
		{name: "feed scope only", caller: feedCaller{source: "pat", scopes: []string{DecisionFeedScope}, owner: true}, body: jevBody},
		{name: "ci scope only", caller: feedCaller{source: "pat", scopes: []string{DecisionCIRequestScope}, owner: true}, body: jevBody},
		{name: "non-owner", caller: feedCaller{source: "pat", scopes: []string{DecisionJevAnswerScope}, owner: false}, body: jevBody},
		{name: "member JWT with the scope row", caller: feedCaller{source: "interactive_jwt", scopes: []string{DecisionJevAnswerScope}, owner: true}, body: jevBody},
		{
			name: "no agent registered", caller: jevService, body: jevBody,
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'agent_decisions_jev' WHERE id = $1`, testWorkspaceID)
			},
		},
		{
			name: "registered agent archived", caller: jevService, body: jevBody,
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, f.jevAgentID)
			},
		},
		{name: "mode shadow", caller: jevService, body: jevBody, setup: func(t *testing.T, f jevCardFixture) { setJev(t, f.jevAgentID, "shadow") }},
		{
			name: "decisions stopped", caller: jevService, body: jevBody,
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{agent_decisions_stopped}', '{"at":"2026-12-16T00:00:00Z"}'::jsonb) WHERE id = $1`, testWorkspaceID)
			},
		},
		{
			name: "class deploy", caller: jevService, body: jevBody,
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'deploy' WHERE id = $1`, f.decisionID())
			},
		},
		{
			name: "class irreversible", caller: jevService, body: jevBody,
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'irreversible' WHERE id = $1`, f.decisionID())
			},
		},
		{name: "option not on card", caller: jevService, body: `{"option":"Option Z","confidence":0.8}`},
		{name: "confidence above one", caller: jevService, body: `{"option":"Option A","confidence":1.01}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newJevCardFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			resp := f.postJevAnswerWithPAT(t, tc.caller, tc.body, nil)
			if resp.Code < 400 || resp.Code >= 500 {
				t.Fatalf("want a 4xx refusal, got %d: %s", resp.Code, resp.Body.String())
			}
			if resp.Map()["code"] != jevAnswerRefusedCode {
				t.Fatalf("code = %v, want %s (%s)", resp.Map()["code"], jevAnswerRefusedCode, resp.Body.String())
			}
			if count := dbfx.Count(t, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1`, f.decisionID()); count != 0 {
				t.Fatalf("refused call created %d answers", count)
			}
		})
	}
}
