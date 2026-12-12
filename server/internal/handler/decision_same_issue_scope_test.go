package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12152: a second ask for the same (human, class, scope_key) on the same
// issue replays the open card instead of opening a duplicate, whatever the
// prose, and --recovers clears against that card.
func TestDecisionRequestSameIssueScopeKeyDedup(t *testing.T) {
	for _, parented := range []bool{false, true} {
		name := "root"
		if parented {
			name = "child"
		}
		t.Run(name, func(t *testing.T) {
			f := newSingleCallFixture(t)
			if parented {
				parent := newSingleCallFixture(t)
				dbfx.Exec(t, `UPDATE issue SET parent_issue_id = $1 WHERE id = $2`, parent.issueID, f.issueID)
			}
			first := f.body()
			first["escalation_class"] = "product_direction"
			first["scope_key"] = "resume-project-artemis"
			dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
			var created map[string]any
			testutil.Call(t, testHandler.RequestDecision, f.call(first)).Want(http.StatusCreated).JSON(&created)

			// The first card came from another agent (the blocked router).
			dbfx.Exec(t, `UPDATE decision_request SET asking_agent_id = (SELECT id FROM agent WHERE workspace_id = $1 AND id <> $2 LIMIT 1) WHERE issue_id = $3`, testWorkspaceID, f.agentID, f.issueID)
			event := recoveringEvent(t, f.issueID, f.humanID)
			second := f.body()
			second["escalation_class"] = "product_direction"
			second["scope_key"] = "resume-project-artemis"
			second["ask"] = structuredDecisionAsk(f.issueID, f.sourceID, "Resume artemis? (different prose)")
			second["recovers"] = event
			var replay map[string]any
			testutil.Call(t, testHandler.RequestDecision, f.call(second)).Want(http.StatusOK).JSON(&replay)
			if replay["id"] != created["id"] {
				t.Fatalf("replay id = %v, want %v", replay["id"], created["id"])
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, f.issueID); n != 1 {
				t.Fatalf("cards = %d, want 1", n)
			}
			if !eventCleared(t, event) {
				t.Fatal("--recovers event not cleared against the open card")
			}

			other := f.body()
			other["escalation_class"] = "product_direction"
			other["scope_key"] = "a-different-scope"
			other["ask"] = structuredDecisionAsk(f.issueID, f.sourceID, "Another question?")
			testutil.Call(t, testHandler.RequestDecision, f.call(other)).Want(http.StatusCreated)
		})
	}
}

// CHE-12570: a later run of the SAME agent asking the same (human, class,
// scope_key) replays the open card: no second card and no second "Decision
// needed" banner, however the prose (and so the ask identity) changed.
func TestDecisionRequestSameAgentScopeKeyReplays(t *testing.T) {
	f := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
	first := f.body()
	first["escalation_class"] = "product_direction"
	first["scope_key"] = "resume-project-artemis"
	var created map[string]any
	testutil.Call(t, testHandler.RequestDecision, f.call(first)).Want(http.StatusCreated).JSON(&created)
	comments, messages, pings := f.counts(t)

	second := f.body()
	second["escalation_class"] = "product_direction"
	second["scope_key"] = "resume-project-artemis"
	second["ask"] = structuredDecisionAsk(f.issueID, f.sourceID, "Resume artemis? (reworded by a later run)")
	var replay map[string]any
	testutil.Call(t, testHandler.RequestDecision, f.call(second)).Want(http.StatusOK).JSON(&replay)

	if replay["id"] != created["id"] {
		t.Fatalf("replay id = %v, want the open card %v", replay["id"], created["id"])
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, f.issueID); n != 1 {
		t.Fatalf("cards = %d, want 1", n)
	}
	if c, m, p := f.counts(t); c != comments || m != messages || p != pings {
		t.Fatalf("counts after replay = (%d, %d, %d), want unchanged (%d, %d, %d): a replay posts no second card or banner", c, m, p, comments, messages, pings)
	}
}

// CHE-12570: an ask-recovery ask (--recovers) for a scope the person already
// answered replays the answered card: no new card, no new banner, and the
// guard event is cleared. A plain ask for the same scope is a new question and
// still opens a card.
func TestDecisionRequestRecoveryOfAnsweredScopeReplays(t *testing.T) {
	f := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE member SET role = 'owner' WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, f.humanID)
	first := f.body()
	first["escalation_class"] = "product_direction"
	first["scope_key"] = "resume-project-artemis"
	var created map[string]any
	testutil.Call(t, testHandler.RequestDecision, f.call(first)).Want(http.StatusCreated).JSON(&created)
	dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE id = $1`, created["id"])
	comments, messages, pings := f.counts(t)

	event := recoveringEvent(t, f.issueID, f.humanID)
	recovery := f.body()
	recovery["escalation_class"] = "product_direction"
	recovery["scope_key"] = "resume-project-artemis"
	recovery["ask"] = structuredDecisionAsk(f.issueID, f.sourceID, "Resume artemis? (recovery re-ask)")
	recovery["recovers"] = event
	var replay map[string]any
	testutil.Call(t, testHandler.RequestDecision, f.call(recovery)).Want(http.StatusOK).JSON(&replay)

	if replay["id"] != created["id"] {
		t.Fatalf("replay id = %v, want the answered card %v", replay["id"], created["id"])
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, f.issueID); n != 1 {
		t.Fatalf("cards = %d, want 1", n)
	}
	if c, m, p := f.counts(t); c != comments || m != messages || p != pings {
		t.Fatalf("counts after recovery replay = (%d, %d, %d), want unchanged (%d, %d, %d)", c, m, p, comments, messages, pings)
	}
	if !eventCleared(t, event) {
		t.Fatal("--recovers event not cleared against the answered card")
	}

	fresh := f.body()
	fresh["escalation_class"] = "product_direction"
	fresh["scope_key"] = "resume-project-artemis"
	fresh["ask"] = structuredDecisionAsk(f.issueID, f.sourceID, "Resume artemis again? (a new question)")
	testutil.Call(t, testHandler.RequestDecision, f.call(fresh)).Want(http.StatusCreated)
}
