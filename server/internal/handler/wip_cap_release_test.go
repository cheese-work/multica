package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12093: moving an issue out of in_progress releases the runs the
// workspace WIP cap is holding, without a poller.
func TestIssueLeavingInProgressReleasesWIPHeldRuns(t *testing.T) {
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || '{"wip_cap": {"limit": 1}}'::jsonb WHERE id = $1`, testWorkspaceID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings = settings - 'wip_cap' WHERE id = $1`, testWorkspaceID)
	})
	runtime := dbfx.Runtime(t, "wip-release-runtime", testutil.Cols{"visibility": "public"})
	agent := dbfx.Agent(t, "wip-release-agent", runtime)
	busy := dbfx.Issue(t, "busy", testutil.Cols{"status": "in_progress"})
	held := dbfx.Task(t, agent, testutil.Cols{
		"runtime_id": runtime, "issue_id": dbfx.Issue(t, "held", testutil.Cols{"status": "todo"}),
		"context": `{"wip_hold": {"reason": "wip_cap", "limit": 1, "in_flight": 1}}`,
	})

	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+busy, map[string]any{"status": "in_review"}), "id", busy)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

	var marked bool
	dbfx.QueryRow(t, `SELECT context ? 'wip_hold' FROM agent_task_queue WHERE id = $1`, held).Scan(&marked)
	if marked {
		t.Fatal("held run kept its wip_hold marker after the in_progress issue left")
	}
}
