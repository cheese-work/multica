package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/stagequeue"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-11108: an issue whose review run was deferred by the stage queue must
// appear in GET /api/issues/{id}/task-runs (both full and active=true) as
// status="stage_queued" with reason_code="stage_queue_full", and disappear
// once a slot frees or the issue leaves the stage.
func TestListTasksByIssueSurfacesStageWaitingEntry(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	reviewerID := reviewerAgent(t, "codex", "gpt-5.5")
	reviewerFull(t, reviewerID, stagequeue.DefaultLimits().For(stagequeue.StageReview))
	issueID := reviewHandoffIssue(t, reviewerID)

	testutil.Call(t, testHandler.MoveIssue, moveStatus(issueID, "agent_review")).Want(http.StatusOK)

	fetchRuns := func(query string) []map[string]any {
		t.Helper()
		req := withURLParam(newRequest(http.MethodGet, "/api/issues/"+issueID+"/task-runs"+query, nil), "id", issueID)
		var out []map[string]any
		testutil.Call(t, testHandler.ListTasksByIssue, req).Want(http.StatusOK).JSON(&out)
		return out
	}

	for _, query := range []string{"", "?active=true"} {
		runs := fetchRuns(query)
		if len(runs) != 1 {
			t.Fatalf("GET /task-runs%s returned %d runs, want 1 stage_queued entry: %+v", query, len(runs), runs)
		}
		got := runs[0]
		if got["status"] != "stage_queued" || got["reason_code"] != "stage_queue_full" || got["agent_id"] != reviewerID {
			t.Fatalf("GET /task-runs%s entry = %+v, want status=stage_queued reason_code=stage_queue_full agent_id=%s", query, got, reviewerID)
		}
		if errStr, _ := got["error"].(string); errStr == "" {
			t.Fatalf("GET /task-runs%s entry missing descriptive error: %+v", query, got)
		}
	}

	// Once a slot frees and the release job starts the real review run, the
	// synthetic stage_queued row is replaced by the real task row.
	freeOneReviewSlot(t, reviewerID)
	if err := testHandler.TaskService.ReleaseStageQueues(t.Context()); err != nil {
		t.Fatalf("release stage queues: %v", err)
	}
	runs := fetchRuns("")
	if len(runs) != 1 || runs[0]["status"] == "stage_queued" {
		t.Fatalf("GET /task-runs after release = %+v, want 1 real task row (no stage_queued)", runs)
	}
}

// CHE-11108: if an issue moves out of agent_review before its deferred run
// starts, the stale stage_queue_waiting row must not appear in task-runs.
func TestListTasksByIssueHidesStaleStageWaitingAfterStatusLeavesStage(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	reviewerID := reviewerAgent(t, "codex", "gpt-5.5")
	reviewerFull(t, reviewerID, stagequeue.DefaultLimits().For(stagequeue.StageReview))
	issueID := reviewHandoffIssue(t, reviewerID)

	testutil.Call(t, testHandler.MoveIssue, moveStatus(issueID, "agent_review")).Want(http.StatusOK)

	// Move back to in_progress before any slot frees.
	dbfx.Exec(t, `UPDATE issue SET status = 'in_progress', assignee_type = NULL, assignee_id = NULL WHERE id = $1`, issueID)

	req := withURLParam(newRequest(http.MethodGet, "/api/issues/"+issueID+"/task-runs", nil), "id", issueID)
	var runs []map[string]any
	testutil.Call(t, testHandler.ListTasksByIssue, req).Want(http.StatusOK).JSON(&runs)
	if len(runs) != 0 {
		t.Fatalf("GET /task-runs after leaving stage = %+v, want 0 entries", runs)
	}
}
