package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-3555 (T1b, plan M17/M18): an answer from any view is checked against the
// live decision. Each dead-answer case is a typed refusal: a stable code prefix
// and its own status, and the refused answer leaves nothing behind.
func TestCardAnswerDeadCasesAreTypedRefusals(test *testing.T) {
	stale := int32(99)
	for name, tc := range map[string]struct {
		setup  func(test *testing.T, fixture askedRecordFixture)
		input  decisionCardAnswerInput
		member string // answering user; empty = the request's human
		status int
		code   string
	}{
		"unauthorized": {member: testUserID, status: http.StatusForbidden, code: "unauthorized_answer:", input: decisionCardAnswerInput{Option: "Option A"}},
		"stale":        {status: http.StatusConflict, code: "stale_answer:", input: decisionCardAnswerInput{Option: "Option A", AnswerRevision: &stale}},
		"expired": {status: http.StatusConflict, code: "expired_answer:", input: decisionCardAnswerInput{Option: "Option A"}, setup: func(test *testing.T, fixture askedRecordFixture) {
			dbfx.Exec(test, `UPDATE decision_request SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, fixture.decision.ID)
		}},
		"superseded": {status: http.StatusConflict, code: "superseded_answer:", input: decisionCardAnswerInput{Option: "Option A"}, setup: func(test *testing.T, fixture askedRecordFixture) {
			dbfx.Exec(test, `UPDATE decision_request SET status = 'cancelled', withdrawn_at = clock_timestamp(), withdraw_reason = 'replaced by a newer ask' WHERE id = $1`, fixture.decision.ID)
		}},
		"used": {status: http.StatusConflict, code: "used_answer:", input: decisionCardAnswerInput{Option: "Option B"}, setup: func(test *testing.T, fixture askedRecordFixture) {
			if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option A"}); err != nil {
				test.Fatal(err)
			}
		}},
	} {
		test.Run(name, func(test *testing.T) {
			if tc.member == testUserID && testUserID == "" {
				test.Skip("no second member")
			}
			fixture := newCardFixture(test)
			if tc.setup != nil {
				tc.setup(test, fixture)
			}
			if tc.member == testUserID && fixture.humanID == testUserID {
				test.Skip("fixture human is the test user")
			}
			who := fixture.humanID
			if tc.member != "" {
				who = tc.member
			}
			answersBefore := dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID)
			_, err := testHandler.answerDecisionRequestTx(fixture.request(), fixture.issue.WorkspaceID, fixture.decision.ID, parseUUID(who), tc.input)
			var refusal decisionIntentRefusal
			if !errors.As(err, &refusal) || refusal.status != tc.status || !strings.HasPrefix(refusal.message, tc.code) {
				test.Fatalf("answer = %v, want %d refusal %q", err, tc.status, tc.code)
			}
			if after := dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID); after != answersBefore {
				test.Fatalf("a refused answer left rows: %d -> %d", answersBefore, after)
			}
		})
	}
}

func TestAnswerSupersededCardReturnsConflict(test *testing.T) {
	fixture := newCardFixture(test)
	byID, answerID := seedAnsweredParentDecision(test, testWorkspaceID, fixture.issueID, fixture.agentID, fixture.humanID, "product_direction", &fixture.humanID, false)
	dbfx.Exec(test, `UPDATE decision_request SET status = 'superseded', superseded_by_decision_id = $2, superseded_by_answer_id = $3, superseded_at = clock_timestamp() WHERE id = $1`, fixture.decision.ID, byID, answerID)

	request := newRequest(http.MethodPost, "/api/decision-requests/"+uuidToString(fixture.decision.ID)+"/answer", map[string]any{"option": "Option A"})
	request = withURLParam(request, "id", uuidToString(fixture.decision.ID))
	request.Header.Set("X-Actor-Source", "interactive_jwt")
	request.Header.Set("X-User-ID", fixture.humanID)
	response := httptest.NewRecorder()
	testHandler.AnswerDecisionRequest(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "superseded_answer:") {
		test.Fatalf("answer response = %d %s, want 409 superseded_answer", response.Code, response.Body.String())
	}
	if count := dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID); count != 0 {
		test.Fatalf("superseded card received %d answers", count)
	}
}

// A card mirrored in another DM is the same decision: the answer is keyed by the
// decision id alone and the answering view names itself. With the original lane
// archived and several active DMs, the named mirror records the answer, the
// archived history stays read-only, and the original view then reads it as used.
func TestAnswerThroughAMirroredViewUpdatesTheOneSharedDecision(test *testing.T) {
	fixture := newCardFixture(test)
	mirror := dbfx.Insert(test, "chat_session", testutil.Cols{"workspace_id": testWorkspaceID, "agent_id": fixture.agentID, "creator_id": fixture.humanID, "title": "Mirror DM"})
	decoy := dbfx.Insert(test, "chat_session", testutil.Cols{"workspace_id": testWorkspaceID, "agent_id": fixture.agentID, "creator_id": fixture.humanID, "title": "Newer unrelated DM"})
	dbfx.Exec(test, `UPDATE chat_session SET status = 'archived' WHERE id = $1`, fixture.sessionID)
	originalMessages := dbfx.Count(test, `SELECT count(*) FROM chat_message WHERE chat_session_id = $1`, fixture.sessionID)
	if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option A"}); err == nil {
		test.Fatal("archived original with no named view recorded an answer")
	}
	if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option A", ViewSessionID: "not-a-uuid"}); err == nil {
		test.Fatal("a malformed view id recorded an answer")
	}
	if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option A", ViewSessionID: fixture.sessionID}); err == nil {
		test.Fatal("the archived original named as the view recorded an answer")
	}
	if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option A", ViewSessionID: mirror}); err != nil {
		test.Fatalf("answer through the named mirror = %v, want recorded", err)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM decision_request WHERE id = $1 AND status = 'answered'`, fixture.decision.ID); n != 1 {
		test.Fatalf("shared decision answered rows = %d, want 1", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1 AND source_chat_session_id = $2`, fixture.decision.ID, mirror); n != 1 {
		test.Fatalf("answers recorded from the mirror = %d, want 1", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM chat_message WHERE chat_session_id IN ($1, $2)`, fixture.sessionID, decoy); n != originalMessages {
		test.Fatalf("archived original and unrelated DM messages %d -> %d, want untouched", originalMessages, n)
	}
	_, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option B", ViewSessionID: mirror})
	var refusal decisionIntentRefusal
	if !errors.As(err, &refusal) || !strings.HasPrefix(refusal.message, "used_answer:") {
		test.Fatalf("second view answer = %v, want used_answer", err)
	}
}

// CHE-3473 D3 routes a decision to a fitting member DM, so the answering view may
// belong to a different agent than the one that asked. The person's own active
// plain DM records the one shared answer; the archived original and an unrelated
// DM stay untouched, and a second answer reads as used.
func TestAnswerThroughAViewOwnedByADifferentAgentRecordsTheSharedDecision(test *testing.T) {
	fixture := newCardFixture(test)
	otherAgent := dbfx.Agent(test, "different view agent", handlerTestRuntimeID(test))
	mirror := dbfx.Insert(test, "chat_session", testutil.Cols{"workspace_id": testWorkspaceID, "agent_id": otherAgent, "creator_id": fixture.humanID, "title": "Other agent DM"})
	decoy := dbfx.Insert(test, "chat_session", testutil.Cols{"workspace_id": testWorkspaceID, "agent_id": otherAgent, "creator_id": fixture.humanID, "title": "Newer unrelated DM"})
	dbfx.Exec(test, `UPDATE chat_session SET status = 'archived' WHERE id = $1`, fixture.sessionID)
	untouched := func() int {
		return dbfx.Count(test, `SELECT count(*) FROM chat_message WHERE chat_session_id IN ($1, $2)`, fixture.sessionID, decoy)
	}
	before := untouched()
	if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option A", ViewSessionID: mirror}); err != nil {
		test.Fatalf("answer through another agent's view = %v, want recorded", err)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1 AND source_chat_session_id = $2`, fixture.decision.ID, mirror); n != 1 {
		test.Fatalf("answers recorded from the other agent's view = %d, want 1", n)
	}
	if n := untouched(); n != before {
		test.Fatalf("archived original and unrelated DM messages %d -> %d, want untouched", before, n)
	}
	_, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option B", ViewSessionID: mirror})
	var refusal decisionIntentRefusal
	if !errors.As(err, &refusal) || !strings.HasPrefix(refusal.message, "used_answer:") {
		test.Fatalf("second view answer = %v, want used_answer", err)
	}
}

// Delivered, read and answered are three stored states on the one decision:
// reading the DM never answers, answering never rewrites delivered or read.
func TestDeliveredReadAnsweredAreSeparateStoredStates(test *testing.T) {
	fixture := newCardFixture(test)
	states := func() (delivered, read bool, status string) {
		dbfx.QueryRow(test, `SELECT ping_notified_at IS NOT NULL, read_at IS NOT NULL, status FROM decision_request WHERE id = $1`, fixture.decision.ID).Scan(&delivered, &read, &status)
		return
	}
	dbfx.Exec(test, `UPDATE decision_request SET ping_notified_at = clock_timestamp() WHERE id = $1`, fixture.decision.ID)
	if d, r, s := states(); !d || r || s != "open" {
		test.Fatalf("after delivery: delivered=%v read=%v status=%s, want true false open", d, r, s)
	}
	session, err := testHandler.Queries.GetChatSession(context.Background(), parseUUID(fixture.sessionID))
	if err != nil {
		test.Fatal(err)
	}
	if _, err := testHandler.markChatSessionRead(context.Background(), session); err != nil {
		test.Fatal(err)
	}
	if d, r, s := states(); !d || !r || s != "open" {
		test.Fatalf("after read: delivered=%v read=%v status=%s, want true true open", d, r, s)
	}
	if _, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option A"}); err != nil {
		test.Fatal(err)
	}
	if d, r, s := states(); !d || !r || s != "answered" {
		test.Fatalf("after answer: delivered=%v read=%v status=%s, want true true answered", d, r, s)
	}
}
