package main

import (
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A decision-approved project move (C24) writes its own project_changed row in
// the approval transaction and flags the event with project_change_recorded.
// The upstream listener that records interactive moves must not add a second
// row for it (CHE-12509), and the internal flag must not reach the fanout.
func TestActivityIssueUpdated_ProjectChangeRecordedIsNotDuplicated(t *testing.T) {
	queries := db.New(testPool)
	bus := events.New()
	registerActivityListeners(bus, queries)

	projectID := workspaceFixture(t).Project(t, "Recorded Move Project")
	issueID := createTestIssue(t, testWorkspaceID, testUserID)
	t.Cleanup(func() {
		cleanupActivities(t, issueID)
		cleanupTestIssue(t, issueID)
	})

	publish := func(recorded bool) {
		payload := map[string]any{
			"issue": handler.IssueResponse{
				ID:          issueID,
				WorkspaceID: testWorkspaceID,
				Title:       "recorded move",
				Status:      "todo",
				Priority:    "none",
				ProjectID:   &projectID,
			},
			"project_changed": true,
		}
		if recorded {
			payload["project_change_recorded"] = true
		}
		bus.Publish(events.Event{
			Type:        protocol.EventIssueUpdated,
			WorkspaceID: testWorkspaceID,
			ActorType:   "member",
			ActorID:     testUserID,
			Payload:     payload,
		})
	}

	publish(true)
	if got := countProjectChanged(t, queries, issueID); got != 0 {
		t.Fatalf("pre-recorded move: listener wrote %d project_changed rows, want 0", got)
	}
	publish(false)
	if got := countProjectChanged(t, queries, issueID); got != 1 {
		t.Fatalf("interactive move: got %d project_changed rows, want 1", got)
	}

	out, ok := projectOutbound(protocol.EventIssueUpdated, map[string]any{
		"project_changed":         true,
		"project_change_recorded": true,
	}).(map[string]any)
	if !ok {
		t.Fatal("projectOutbound did not return a map")
	}
	if _, leaked := out["project_change_recorded"]; leaked {
		t.Fatal("project_change_recorded leaked into the realtime payload")
	}
}

func countProjectChanged(t *testing.T, queries *db.Queries, issueID string) int {
	t.Helper()
	n := 0
	for _, a := range listActivitiesForIssue(t, queries, issueID) {
		if a.Action == "project_changed" {
			n++
		}
	}
	return n
}
