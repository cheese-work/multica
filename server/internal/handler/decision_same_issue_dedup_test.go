package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// secondAgentOn is another agent with its own running task on the same issue,
// asking the same person: the blocked router next to the issue's own agent
// (CHE-12152).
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

func openCardCount(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1 AND status = 'open'`, issueID)
}

// TestDecisionRefusesSameIssueCrossAgentScopeDuplicate: a second agent asking
// the same person the same scope on the same issue, with different prose, must
// not open a second card, on a root issue and on a child issue (CHE-12152).
func TestDecisionRefusesSameIssueCrossAgentScopeDuplicate(t *testing.T) {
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

			var refused map[string]any
			testutil.Call(t, testHandler.RequestDecision, second.call(scopedBody(second, "project:artemis:resume"))).Want(http.StatusConflict).JSON(&refused)
			if refused["code"] != duplicateOpenDecisionCode {
				t.Fatalf("refusal code = %v, want %s (body=%+v)", refused["code"], duplicateOpenDecisionCode, refused)
			}
			if got := openCardCount(t, first.issueID); got != 1 {
				t.Fatalf("open cards = %d, want 1", got)
			}
		})
	}
}

// TestDecisionSameIssueDuplicateRecoversClearsEvent: the second agent is an
// ask-recovery run. The open card already serves its ask, so --recovers clears
// the event against that card and no second card exists.
func TestDecisionSameIssueDuplicateRecoversClearsEvent(t *testing.T) {
	first := newSingleCallFixture(t)
	second := secondAgentOn(t, first)
	var card map[string]any
	testutil.Call(t, testHandler.RequestDecision, first.call(scopedBody(first, "project:artemis:resume"))).Want(http.StatusCreated).JSON(&card)

	event := recoveringEvent(t, first.issueID, first.humanID)
	dbfx.Exec(t, `UPDATE ask_guard_event SET created_at = clock_timestamp() + interval '1 hour' WHERE id = $1`, event) // newer than the card: only --recovers can clear it
	body := scopedBody(second, "project:artemis:resume")
	body["recovers"] = event
	var replayed map[string]any
	testutil.Call(t, testHandler.RequestDecision, second.call(body)).Want(http.StatusOK).JSON(&replayed)
	if replayed["id"] != card["id"] {
		t.Fatalf("deduped request id = %v, want the open card %v", replayed["id"], card["id"])
	}
	if !eventCleared(t, event) {
		t.Fatal("--recovers left the ask guard event open: ask-recovery would report the run ended without the decision request")
	}
	if got := openCardCount(t, first.issueID); got != 1 {
		t.Fatalf("open cards = %d, want 1", got)
	}

	// A guard event of another person is still refused and stays open.
	other := dbfx.User(t, "Other human", "dedup-"+uuid.NewString()+"@test.invalid")
	dbfx.Insert(t, "member", testutil.Cols{"workspace_id": testWorkspaceID, "user_id": other, "role": "member"})
	foreign := recoveringEvent(t, first.issueID, other)
	bad := scopedBody(second, "project:artemis:resume")
	bad["recovers"] = foreign
	testutil.Call(t, testHandler.RequestDecision, second.call(bad)).Want(http.StatusBadRequest)
	if eventCleared(t, foreign) {
		t.Fatal("a deduped request cleared another person's event")
	}
}

// TestDecisionSameIssueDedupLeavesOtherAsksAlone: a different scope, a different
// class and the same agent's own replay keep working.
func TestDecisionSameIssueDedupLeavesOtherAsksAlone(t *testing.T) {
	first := newSingleCallFixture(t)
	second := secondAgentOn(t, first)
	testutil.Call(t, testHandler.RequestDecision, first.call(scopedBody(first, "project:artemis:resume"))).Want(http.StatusCreated)

	testutil.Call(t, testHandler.RequestDecision, second.call(scopedBody(second, "project:artemis:other-question"))).Want(http.StatusCreated)

	otherClass := scopedBody(second, "project:artemis:resume")
	otherClass["escalation_class"] = "reversible"
	otherClass["ask"] = structuredDecisionAsk(first.issueID, second.sourceID, "Is the reversible change fine?")
	testutil.Call(t, testHandler.RequestDecision, second.call(otherClass)).Want(http.StatusCreated)

	// The first agent's identical retry is still a 200 replay, not a refusal.
	testutil.Call(t, testHandler.RequestDecision, first.call(scopedBody(first, "project:artemis:resume"))).Want(http.StatusOK)
}

// TestDecisionSameIssueDedupOnIntentPath: the two-step --decision-intent path
// refuses the same duplicate.
func TestDecisionSameIssueDedupOnIntentPath(t *testing.T) {
	first := newSingleCallFixture(t)
	second := secondAgentOn(t, first)
	testutil.Call(t, testHandler.RequestDecision, first.call(scopedBody(first, "project:artemis:resume"))).Want(http.StatusCreated)

	openLaneIntent(t, second.intentFixture, second.mention())
	body := scopedBody(second, "project:artemis:resume")
	body["new_dm"] = true
	var refused map[string]any
	testutil.Call(t, testHandler.RequestDecision, second.call(body)).Want(http.StatusConflict).JSON(&refused)
	if refused["code"] != duplicateOpenDecisionCode {
		t.Fatalf("refusal code = %v, want %s (body=%+v)", refused["code"], duplicateOpenDecisionCode, refused)
	}
	if got := openCardCount(t, first.issueID); got != 1 {
		t.Fatalf("open cards = %d, want 1", got)
	}
}
