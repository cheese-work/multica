package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// secondAgentOn is another agent with its own running task on the same issue,
// asking the same person: the blocked router next to the issue's own agent.
func secondAgentOn(t *testing.T, first singleCallFixture) singleCallFixture {
	t.Helper()
	second := first
	second.agentName = "decision-second-" + uuid.NewString()[:8]
	second.agentID = createHandlerTestAgent(t, second.agentName, []byte("[]"))
	second.taskID = dbfx.Task(t, second.agentID, testutil.Cols{"issue_id": first.issueID, "status": "running", "runtime_id": handlerTestRuntimeID(t)})
	second.sourceID = dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": first.issueID, "author_type": "agent", "author_id": second.agentID, "source_task_id": second.taskID, "content": "Second agent source context."})
	second.details = structuredDecisionAsk(first.issueID, second.sourceID, "Resume the paused project so the blocked work can run?")
	second.details.AskedBy = second.agentName
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM decision_intent WHERE issue_id = $1`, first.issueID)
	})
	return second
}

func scopedBody(fixture singleCallFixture, scopeKey string) map[string]any {
	body := fixture.body()
	body["escalation_class"] = "product_direction"
	body["scope_key"] = scopeKey
	return body
}

// TestDecisionSameIssueReplayOnIntentPath: the two-step path answers a
// cross-agent duplicate with the open card, and the replay completes the
// intent: its target is consumed by that card, so the window cannot be reused
// or time out into ask-guard recovery.
func TestDecisionSameIssueReplayOnIntentPath(t *testing.T) {
	for _, shape := range []string{"root", "child"} {
		t.Run(shape, func(t *testing.T) {
			first := newSingleCallFixture(t)
			if shape == "child" {
				parent := dbfx.Issue(t, "Parent of the asked issue", nil)
				dbfx.Exec(t, `UPDATE issue SET parent_issue_id = $1 WHERE id = $2`, parent, first.issueID)
			}
			second := secondAgentOn(t, first)
			var card map[string]any
			testutil.Call(t, testHandler.RequestDecision, first.call(scopedBody(first, "project:artemis:resume"))).Want(http.StatusCreated).JSON(&card)

			intentID, _ := openLaneIntent(t, second.intentFixture, second.mention())
			event := recoveringEvent(t, first.issueID, first.humanID)
			dbfx.Exec(t, `UPDATE ask_guard_event SET created_at = clock_timestamp() + interval '1 hour' WHERE id = $1`, event)
			body := scopedBody(second, "project:artemis:resume")
			body["new_dm"] = true
			body["recovers"] = event
			var replayed map[string]any
			testutil.Call(t, testHandler.RequestDecision, second.call(body)).Want(http.StatusOK).JSON(&replayed)
			if replayed["id"] != card["id"] {
				t.Fatalf("replay id = %v, want the open card %v", replayed["id"], card["id"])
			}
			if got := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, first.issueID); got != 1 {
				t.Fatalf("cards = %d, want 1", got)
			}
			if !eventCleared(t, event) {
				t.Fatal("--recovers event not cleared")
			}
			if got := dbfx.Count(t, `SELECT count(*) FROM decision_intent WHERE id = $1 AND consumed_at IS NOT NULL AND sealed_at IS NOT NULL AND consumed_by_request_id = $2`, intentID, card["id"]); got != 1 {
				t.Fatal("the replay left the intent pending")
			}
			if got := dbfx.Count(t, `SELECT count(*) FROM decision_intent_target WHERE decision_intent_id = $1 AND consumed_at IS NULL`, intentID); got != 0 {
				t.Fatal("the replay left the intent target unconsumed")
			}
		})
	}
}

// TestDecisionSameIssueReplayClearsEventOfCardThatAlreadyRecovered: the open
// card already answered one guard event; a second agent's --recovers for
// another event still clears, instead of failing on the card's clearing slot.
func TestDecisionSameIssueReplayClearsEventOfCardThatAlreadyRecovered(t *testing.T) {
	first := newSingleCallFixture(t)
	second := secondAgentOn(t, first)
	own := recoveringEvent(t, first.issueID, first.humanID)
	body := scopedBody(first, "project:artemis:resume")
	body["recovers"] = own
	testutil.Call(t, testHandler.RequestDecision, first.call(body)).Want(http.StatusCreated)

	event := recoveringEvent(t, first.issueID, first.humanID)
	dbfx.Exec(t, `UPDATE ask_guard_event SET created_at = clock_timestamp() + interval '1 hour' WHERE id = $1`, event)
	again := scopedBody(second, "project:artemis:resume")
	again["recovers"] = event
	testutil.Call(t, testHandler.RequestDecision, second.call(again)).Want(http.StatusOK)
	if !eventCleared(t, event) {
		t.Fatal("--recovers left the event open: ask recovery would report the run ended without the decision request")
	}
}
