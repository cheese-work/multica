package handler

import (
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12368: a rule an agent registers over HTTP replays an event its run
// already saw, and only through the trusted task identity. The X-Task-ID
// header alone never opens the backfill window.
func TestIssueWakeupBackfillRequiresTrustedRun(t *testing.T) {
	issue := dbfx.Issue(t, "wake backfill api")
	agent := dbfx.Agent(t, "wake backfill api", testRuntimeID)
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue)
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN(SELECT id FROM issue_wakeup WHERE issue_id=$1)", issue)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue)
	run := dbfx.Task(t, agent, testutil.Cols{"runtime_id": testRuntimeID, "issue_id": issue, "status": "running",
		"started_at": testutil.Raw("now()-interval '10 minutes'"), "originator_user_id": testUserID, "accountable_user_id": testUserID})
	dbfx.Comment(t, issue, "stale", testutil.Cols{"created_at": testutil.Raw("now()-interval '1 hour'")})
	fresh := dbfx.Comment(t, issue, "after the run started")

	register := func(trusted bool) string {
		t.Helper()
		req := withURLParam(newRequest("POST", "/", map[string]any{"agent_id": agent, "kind": "event", "event_types": []string{"comment.created"}, "instruction": "react"}), "id", issue)
		req.Header.Set("X-Task-ID", run)
		if trusted {
			req.Header.Set("X-Agent-ID", agent)
			req.Header.Set("X-Actor-Source", "task_token")
		}
		rec := httptest.NewRecorder()
		testHandler.CreateIssueWakeup(rec, req)
		if rec.Code != 201 {
			t.Fatalf("create %d: %s", rec.Code, rec.Body.String())
		}
		var id string
		dbfx.QueryRow(t, "SELECT id FROM issue_wakeup WHERE issue_id=$1 ORDER BY created_at DESC LIMIT 1", issue).Scan(&id)
		return id
	}

	untrusted := register(false)
	if n := dbfx.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1", untrusted); n != 0 {
		t.Fatalf("a bare X-Task-ID backfilled %d receipts", n)
	}
	trusted := register(true)
	if n := dbfx.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1", trusted); n != 1 {
		t.Fatalf("the trusted run backfilled %d receipts, want 1 (the stale comment must not count)", n)
	}
	var key string
	dbfx.QueryRow(t, "SELECT payload->>'comment_id' FROM issue_wakeup_receipt WHERE wakeup_id=$1", trusted).Scan(&key)
	if key != fresh {
		t.Fatalf("backfilled comment %s, want %s", key, fresh)
	}
}
