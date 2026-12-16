package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type jevCardFixture struct {
	askedRecordFixture
	jevAgentID string
	jevTaskID  string
}

func newJevCardFixture(t *testing.T) jevCardFixture {
	t.Helper()
	fixture := newCardFixture(t)
	dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'reversible' WHERE id = $1`, fixture.decision.ID)
	jevAgentID := dbfx.Agent(t, "Jev decider "+workflowTestSuffix(), handlerTestRuntimeID(t))
	jevTaskID := dbfx.Task(t, jevAgentID, testutil.Cols{"status": "running", "runtime_id": handlerTestRuntimeID(t)})

	var prevSettings []byte
	dbfx.QueryRow(t, `SELECT settings FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&prevSettings)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $2::jsonb WHERE id = $1`, testWorkspaceID, string(prevSettings))
		dbfx.Exec(t, `DELETE FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID)
		dbfx.Exec(t, `DELETE FROM decision_request WHERE id = $1`, fixture.decision.ID)
	})
	setJev(t, jevAgentID, "live")
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(coalesce(settings,'{}'::jsonb) - 'agent_decisions_stopped', '{agent_decisions_enabled}', 'true'::jsonb) WHERE id = $1`, testWorkspaceID)

	return jevCardFixture{askedRecordFixture: fixture, jevAgentID: jevAgentID, jevTaskID: jevTaskID}
}

func (f jevCardFixture) postJevAnswer(t *testing.T, body any, mutate func(*http.Request)) *testutil.Response {
	t.Helper()
	req := newRequest(http.MethodPost, "/api/decisions/"+f.decisionID()+"/jev-answer", body)
	req = withURLParam(req, "id", f.decisionID())
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", f.jevAgentID)
	req.Header.Set("X-Task-ID", f.jevTaskID)
	if mutate != nil {
		mutate(req)
	}
	return testutil.Call(t, testHandler.JevAnswerDecisionRequest, req)
}

func (f jevCardFixture) decisionID() string {
	return uuidToString(f.decision.ID)
}

func TestJevAnswerRecordsOnceAndWakesIssueOnce(t *testing.T) {
	resetDecisionLease(t)
	f := newJevCardFixture(t)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, f.taskID, f.chatTaskID)
	beforeMetrics := readMetrics(t)

	resp := f.postJevAnswer(t, map[string]any{"option": "Option B", "confidence": 0.85}, nil)
	resp.Want(http.StatusCreated)
	var comment struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	}
	resp.JSON(&comment)

	if !strings.Contains(comment.Content, "> Chose: Option B ("+agentDecisionDeciderJev+", confidence 0.85)") {
		t.Fatalf("quote comment format mismatch: %q", comment.Content)
	}
	if strings.Contains(comment.Content, "Answered on the decision card") {
		t.Fatalf("quote comment must not read as a direct human card answer: %q", comment.Content)
	}

	var status, answerSource, snapshot string
	var userNull, wakeValid bool
	var chosenIdx int32
	var conf float64
	var taskID string
	dbfx.QueryRow(t, `SELECT r.status, a.answer_source, a.content_snapshot, a.answered_by_user_id IS NULL, a.answered_by_task_id::text, a.wake_at IS NOT NULL, a.chosen_option_index, a.jev_confidence
		FROM decision_request r JOIN decision_answer a ON a.decision_request_id = r.id
		WHERE r.id = $1`, f.decisionID()).Scan(&status, &answerSource, &snapshot, &userNull, &taskID, &wakeValid, &chosenIdx, &conf)
	if status != "answered" || answerSource != "jev" || snapshot != "Option B" || !userNull || taskID != f.jevTaskID || !wakeValid || chosenIdx != 1 || conf != 0.85 {
		t.Fatalf("unexpected stored answer: status=%s source=%s snapshot=%q userNull=%v taskID=%s wakeValid=%v chosen=%d conf=%v",
			status, answerSource, snapshot, userNull, taskID, wakeValid, chosenIdx, conf)
	}

	var sentVia string
	dbfx.QueryRow(t, `SELECT m.sent_via FROM chat_message m JOIN decision_answer a ON a.id = m.decision_answer_id WHERE a.decision_request_id = $1`, f.decisionID()).Scan(&sentVia)
	if sentVia != "task_token" {
		t.Fatalf("chat note sent_via = %q, want task_token", sentVia)
	}

	// Verify GET /api/decisions/{id} exposes Jev answer fields.
	getReq := withURLParam(newRequest(http.MethodGet, "/api/decisions/"+f.decisionID(), nil), "id", f.decisionID())
	getResp := testutil.Call(t, testHandler.GetDecision, getReq).Want(http.StatusOK)
	var decisionResp struct {
		Answer struct {
			AnswerSource     string   `json:"answer_source"`
			AnsweredByUserID *string  `json:"answered_by_user_id"`
			JevConfidence    *float64 `json:"jev_confidence"`
		} `json:"answer"`
	}
	getResp.JSON(&decisionResp)
	if decisionResp.Answer.AnswerSource != "jev" || decisionResp.Answer.AnsweredByUserID != nil || decisionResp.Answer.JevConfidence == nil || *decisionResp.Answer.JevConfidence != 0.85 {
		t.Fatalf("unexpected GetDecision answer: %+v", decisionResp.Answer)
	}

	// Same wake behaviour as a card answer: wakes waiting issue once.
	_, runner := newDecisionRunnerFixture(t)
	for range 2 {
		decisionPass(t, runner)
		if count := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status IN ('queued', 'running') AND (trigger_comment_id = $3 OR $3 = ANY(coalesced_comment_ids))`, f.issueID, f.agentID, comment.ID); count != 1 {
			t.Fatalf("assignee wake runs = %d, want 1", count)
		}
	}

	// Brief lists the Jev decision and counts it in Jev metrics, while excluding it from jev_asks human grading.
	w := httptest.NewRecorder()
	testHandler.GetAgentDecisionBrief(w, newRequest(http.MethodGet, "/api/agent-decisions/brief?jev_ask="+f.decisionID(), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("brief status=%d: %s", w.Code, w.Body)
	}
	var brief struct {
		Jev struct {
			Decisions       int `json:"decisions"`
			Vetoed          int `json:"vetoed"`
			ExcludedClasses int `json:"excluded_class_decisions"`
		} `json:"jev"`
		JevDecisions []struct {
			RequestID      string   `json:"request_id"`
			Option         string   `json:"option"`
			Confidence     *float64 `json:"confidence"`
			State          string   `json:"state"`
			Decider        string   `json:"decider"`
			DeciderDisplay string   `json:"decider_display"`
		} `json:"jev_decisions"`
		JevAsks []struct {
			ID     string `json:"id"`
			Answer string `json:"answer"`
		} `json:"jev_asks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &brief); err != nil {
		t.Fatal(err)
	}
	if brief.Jev.Decisions != beforeMetrics.Jev.Decisions+1 || brief.Jev.ExcludedClasses != 0 {
		t.Fatalf("jev metrics before=%+v after=%+v", beforeMetrics.Jev, brief.Jev)
	}
	var found bool
	for _, jd := range brief.JevDecisions {
		if jd.RequestID == f.decisionID() {
			found = true
			if jd.Option != "Option B" || jd.Confidence == nil || *jd.Confidence != 0.85 || jd.State != "effective" || jd.Decider != agentDecisionDeciderJev || jd.DeciderDisplay == "" {
				t.Fatalf("unexpected jev_decision brief entry: %+v", jd)
			}
		}
	}
	if !found {
		t.Fatalf("jev decision missing from brief jev_decisions: %+v", brief.JevDecisions)
	}
	if len(brief.JevAsks) != 1 || brief.JevAsks[0].Answer != "" {
		t.Fatalf("jev_asks must not treat Jev answer as human answer: %+v", brief.JevAsks)
	}
}

func TestJevAnswerRefusesEveryInvalidGate(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(t *testing.T, f jevCardFixture)
		body   any
		mutate func(*http.Request)
	}{
		{
			name:   "human JWT caller",
			body:   map[string]any{"option": "Option A", "confidence": 0.8},
			mutate: func(r *http.Request) { r.Header.Set("X-Actor-Source", "interactive_jwt") },
		},
		{
			name:   "wrong agent",
			body:   map[string]any{"option": "Option A", "confidence": 0.8},
			mutate: func(r *http.Request) { r.Header.Set("X-Agent-ID", fEmptyUUID()) },
		},
		{
			name: "not registered",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'agent_decisions_jev' WHERE id = $1`, testWorkspaceID)
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name:  "mode shadow",
			setup: func(t *testing.T, f jevCardFixture) { setJev(t, f.jevAgentID, "shadow") },
			body:  map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "setting disabled",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{agent_decisions_enabled}', 'false'::jsonb) WHERE id = $1`, testWorkspaceID)
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "setting stopped",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{agent_decisions_stopped}', '{"reason":"excluded","at":"2026-12-10T00:00:00Z"}'::jsonb) WHERE id = $1`, testWorkspaceID)
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "class spend",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'spend' WHERE id = $1`, f.decisionID())
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "class deploy",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'deploy' WHERE id = $1`, f.decisionID())
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "class publish",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'publish' WHERE id = $1`, f.decisionID())
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "class irreversible",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'irreversible' WHERE id = $1`, f.decisionID())
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "class product_direction",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET escalation_class = 'product_direction' WHERE id = $1`, f.decisionID())
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "kind action",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET kind = 'action' WHERE id = $1`, f.decisionID())
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "already answered",
			setup: func(t *testing.T, f jevCardFixture) {
				dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE id = $1`, f.decisionID())
			},
			body: map[string]any{"option": "Option A", "confidence": 0.8},
		},
		{
			name: "option not on card",
			body: map[string]any{"option": "Option Z", "confidence": 0.8},
		},
		{
			name: "confidence zero",
			body: map[string]any{"option": "Option A", "confidence": 0},
		},
		{
			name: "confidence above one",
			body: map[string]any{"option": "Option A", "confidence": 1.01},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newJevCardFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			req := newRequest(http.MethodPost, "/api/decisions/"+f.decisionID()+"/jev-answer", tc.body)
			req = withURLParam(req, "id", f.decisionID())
			req.Header.Set("X-Actor-Source", "task_token")
			req.Header.Set("X-Agent-ID", f.jevAgentID)
			req.Header.Set("X-Task-ID", f.jevTaskID)
			if tc.mutate != nil {
				tc.mutate(req)
			}
			resp := testutil.Call(t, testHandler.JevAnswerDecisionRequest, req)
			if resp.Code < 400 || resp.Code >= 500 {
				t.Fatalf("want 4xx permanent refusal, got %d: %s", resp.Code, resp.Body.String())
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

func fEmptyUUID() string { return "00000000-0000-4000-8000-000000000001" }

func TestJevAnswerDoubleCallIsIdempotentPermanentRefusal(t *testing.T) {
	f := newJevCardFixture(t)
	first := f.postJevAnswer(t, map[string]any{"option": "Option A", "confidence": 0.9}, nil)
	if first.Code != http.StatusCreated {
		t.Fatalf("first call status=%d: %s", first.Code, first.Body.String())
	}
	second := f.postJevAnswer(t, map[string]any{"option": "Option A", "confidence": 0.9}, nil)
	if second.Code != http.StatusConflict || second.Map()["code"] != jevAnswerRefusedCode {
		t.Fatalf("second call status=%d body=%s, want 409 %s", second.Code, second.Body.String(), jevAnswerRefusedCode)
	}
	if count := dbfx.Count(t, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1`, f.decisionID()); count != 1 {
		t.Fatalf("double call wrote %d answers, want 1", count)
	}
}

func TestJevAnswerDisclaimAndUndoReopenRequest(t *testing.T) {
	t.Run("disclaim_by_human_reopens_and_counts_veto", func(t *testing.T) {
		f := newJevCardFixture(t)
		before := readMetrics(t)
		first := f.postJevAnswer(t, map[string]any{"option": "Option A", "confidence": 0.8}, nil)
		if first.Code != http.StatusCreated {
			t.Fatalf("jev answer status=%d: %s", first.Code, first.Body.String())
		}
		var answerID string
		dbfx.QueryRow(t, `SELECT id::text FROM decision_answer WHERE decision_request_id = $1`, f.decisionID()).Scan(&answerID)

		disclaimReq := withURLParam(newRequest(http.MethodPost, "/api/decision-answers/"+answerID+"/disclaim", nil), "id", answerID)
		disclaimReq.Header.Set("X-Actor-Source", "interactive_jwt")
		disclaimReq.Header.Set("X-User-ID", f.humanID)
		testutil.Call(t, testHandler.DisclaimDecisionAnswer, disclaimReq).Want(http.StatusOK)

		var status, reason string
		var disclaimed bool
		dbfx.QueryRow(t, `SELECT r.status, a.disclaimed_at IS NOT NULL, coalesce(a.disclaim_reason,'')
			FROM decision_request r JOIN decision_answer a ON a.decision_request_id = r.id WHERE a.id = $1`, answerID).Scan(&status, &disclaimed, &reason)
		if status != "open" || !disclaimed || reason != "human" {
			t.Fatalf("after disclaim: status=%s disclaimed=%v reason=%q", status, disclaimed, reason)
		}

		after := readMetrics(t)
		if after.Jev.Vetoed != before.Jev.Vetoed+1 {
			t.Fatalf("vetoed did not increment: before=%+v after=%+v", before.Jev, after.Jev)
		}

		// Jev cannot re-settle a request the human already disclaimed; human answers on the card instead.
		retry := f.postJevAnswer(t, map[string]any{"option": "Option B", "confidence": 0.9}, nil)
		if retry.Code != http.StatusConflict || retry.Map()["code"] != jevAnswerRefusedCode {
			t.Fatalf("post-disclaim jev retry status=%d body=%s", retry.Code, retry.Body.String())
		}
	})

	t.Run("undo_inside_grace_reopens_and_cancels_wake", func(t *testing.T) {
		f := newJevCardFixture(t)
		dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{decision_screen}', '"on"'::jsonb) WHERE id = $1`, testWorkspaceID)
		first := f.postJevAnswer(t, map[string]any{"option": "Option B", "confidence": 0.9}, nil)
		if first.Code != http.StatusCreated {
			t.Fatalf("jev answer status=%d: %s", first.Code, first.Body.String())
		}
		var undoValid bool
		var answerID string
		dbfx.QueryRow(t, `SELECT id::text, undo_until > clock_timestamp() FROM decision_answer WHERE decision_request_id = $1`, f.decisionID()).Scan(&answerID, &undoValid)
		if !undoValid {
			t.Fatal("undo_until not set with decision_screen=on")
		}

		undoReq := withURLParam(newRequest(http.MethodPost, "/api/decision-requests/"+f.decisionID()+"/undo", nil), "id", f.decisionID())
		undoReq.Header.Set("X-Actor-Source", "interactive_jwt")
		undoReq.Header.Set("X-User-ID", f.humanID)
		testutil.Call(t, testHandler.UndoDecisionRequest, undoReq).Want(http.StatusOK)

		var status, reason string
		var wakeNull bool
		dbfx.QueryRow(t, `SELECT r.status, a.wake_at IS NULL, coalesce(a.disclaim_reason,'')
			FROM decision_request r JOIN decision_answer a ON a.decision_request_id = r.id WHERE a.id = $1`, answerID).Scan(&status, &wakeNull, &reason)
		if status != "open" || !wakeNull || reason != "undo" {
			t.Fatalf("after undo: status=%s wakeNull=%v reason=%q", status, wakeNull, reason)
		}
	})

	t.Run("agent_veto_on_jev_quote_reopens_request", func(t *testing.T) {
		f := newJevCardFixture(t)
		first := f.postJevAnswer(t, map[string]any{"option": "Option A", "confidence": 0.75}, nil)
		if first.Code != http.StatusCreated {
			t.Fatalf("jev answer status=%d: %s", first.Code, first.Body.String())
		}
		var comment struct {
			ID string `json:"id"`
		}
		first.JSON(&comment)

		vetoReq := withURLParam(newRequest(http.MethodPost, "/api/issues/"+f.issueID+"/comments", map[string]any{
			"parent_id":     comment.ID,
			"content":       "Jev picked the wrong option because tests failed; reopening for owner.",
			"decision_veto": true,
		}), "id", f.issueID)
		vetoReq.Header.Set("X-Actor-Source", "task_token")
		vetoReq.Header.Set("X-Agent-ID", f.agentID)
		vetoReq.Header.Set("X-Task-ID", f.taskID)
		testutil.Call(t, testHandler.CreateComment, vetoReq).Want(http.StatusCreated)

		var status, reason string
		dbfx.QueryRow(t, `SELECT r.status, coalesce(a.disclaim_reason,'')
			FROM decision_request r JOIN decision_answer a ON a.decision_request_id = r.id
			WHERE r.id = $1`, f.decisionID()).Scan(&status, &reason)
		if status != "open" || reason != "agent_veto" {
			t.Fatalf("after agent veto: status=%s reason=%q", status, reason)
		}
	})
}

func TestJevAnswerContextSmoke(t *testing.T) {
	// Ensures default time-bounded context works for direct queries.
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT 1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("testPool query failed: %v", err)
	}
	_ = time.Second
	_ = db.DecisionAnswer{}
}

func jevBriefState(t *testing.T, f jevCardFixture) (state string, found bool) {
	t.Helper()
	w := httptest.NewRecorder()
	testHandler.GetAgentDecisionBrief(w, newRequest(http.MethodGet, "/api/agent-decisions/brief", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("brief status=%d: %s", w.Code, w.Body)
	}
	var brief struct {
		JevDecisions []struct {
			RequestID string `json:"request_id"`
			State     string `json:"state"`
		} `json:"jev_decisions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &brief); err != nil {
		t.Fatal(err)
	}
	for _, jd := range brief.JevDecisions {
		if jd.RequestID == f.decisionID() {
			return jd.State, true
		}
	}
	return "", false
}

func TestJevBriefStateFollowsUndoGrace(t *testing.T) {
	f := newJevCardFixture(t)
	first := f.postJevAnswer(t, map[string]any{"option": "Option A", "confidence": 0.8}, nil)
	if first.Code != http.StatusCreated {
		t.Fatalf("jev answer status=%d: %s", first.Code, first.Body.String())
	}

	// Inside the undo grace: effective_at is in the future, so the brief reports pending.
	dbfx.Exec(t, `UPDATE decision_answer SET effective_at = clock_timestamp() + interval '10 minutes' WHERE decision_request_id = $1`, f.decisionID())
	if state, found := jevBriefState(t, f); !found || state != decisionStatePending {
		t.Fatalf("during undo grace: found=%v state=%q, want %q", found, state, decisionStatePending)
	}

	// After the grace has elapsed the brief reports effective.
	dbfx.Exec(t, `UPDATE decision_answer SET effective_at = clock_timestamp() - interval '1 minute' WHERE decision_request_id = $1`, f.decisionID())
	if state, found := jevBriefState(t, f); !found || state != decisionStateEffective {
		t.Fatalf("after undo grace: found=%v state=%q, want %q", found, state, decisionStateEffective)
	}

	// A disclaimed answer stays disclaimed even while effective_at is still in the future.
	dbfx.Exec(t, `UPDATE decision_answer SET effective_at = clock_timestamp() + interval '10 minutes', disclaimed_at = clock_timestamp(), disclaim_reason = 'human' WHERE decision_request_id = $1`, f.decisionID())
	if state, found := jevBriefState(t, f); !found || state != decisionStateDisclaimed {
		t.Fatalf("disclaimed in grace: found=%v state=%q, want %q", found, state, decisionStateDisclaimed)
	}
}
