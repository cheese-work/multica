package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestDecisionRequestDoesNotWriteShadowObservation(t *testing.T) {
	fixture := newRequestCoreFixture(t, false)
	var created map[string]any
	request := newRequest(http.MethodPost, "/api/decisions", map[string]any{"issue_id": fixture.issueID, "session_id": fixture.sessionID, "ask": fixture.unorderedAsk(), "escalation_class": "reversible"})
	request.Header.Set("X-Actor-Source", "task_token")
	request.Header.Set("X-Agent-ID", fixture.agentID)
	request.Header.Set("X-Task-ID", fixture.taskID)
	testutil.Call(t, testHandler.RequestDecision, request).Want(http.StatusCreated).JSON(&created)
	requestID := created["id"].(string)
	var observations, predictions int
	dbfx.QueryRow(t, `SELECT (SELECT count(*) FROM system1_observation WHERE kind = 'decision' AND subject_id = $1), (SELECT count(*) FROM system1_prediction p JOIN system1_observation o ON o.id = p.observation_id WHERE o.kind = 'decision' AND o.subject_id = $1)`, requestID).Scan(&observations, &predictions)
	if observations != 0 || predictions != 0 {
		t.Fatalf("shadow observations = %d, predictions = %d; want neither", observations, predictions)
	}
	if firstOption(t, requestID) != "Hold" {
		t.Fatal("the recommended option was not stored first")
	}
}

func TestWaiverRequestDoesNotWriteShadowObservation(t *testing.T) {
	fixture := newRequestCoreFixture(t, false)
	var created map[string]any
	postRawAsk(t, fixture, waiverAsk(t, fixture, nil)).Want(http.StatusCreated).JSON(&created)
	requestID := created["id"].(string)
	var observations int
	dbfx.QueryRow(t, `SELECT count(*) FROM system1_observation WHERE kind = 'decision' AND subject_id = $1`, requestID).Scan(&observations)
	if observations != 0 {
		t.Fatalf("waiver created %d shadow observations", observations)
	}
}
