package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12093: moving an issue out of in_progress wakes the runs the WIP cap is
// holding. Admission stays with the claim.
func TestIssueLeavingInProgressReleasesWIPHeldRuns(t *testing.T) {
	// The handler tests share one workspace, so size the cap from what is in
	// flight now: after "busy" leaves, exactly one slot is free.
	runtime := dbfx.Runtime(t, "wip-release-runtime", testutil.Cols{"visibility": "public"})
	agent := dbfx.Agent(t, "wip-release-agent", runtime)
	busy := dbfx.Issue(t, "busy", testutil.Cols{"status": "in_progress"})
	inFlight, err := testHandler.Queries.CountWIPInFlight(context.Background(), db.CountWIPInFlightParams{WorkspaceID: util.MustParseUUID(testWorkspaceID)})
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('wip_cap', jsonb_build_object('limit', $2::int, 'exclude_coordinators', false)) WHERE id = $1`, testWorkspaceID, inFlight)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings = settings - 'wip_cap' WHERE id = $1`, testWorkspaceID)
	})
	heldIssue := dbfx.Issue(t, "held", testutil.Cols{"status": "todo"})
	held := dbfx.Task(t, agent, testutil.Cols{
		"runtime_id": runtime, "issue_id": heldIssue,
		"context": `{"wip_hold": {"reason": "wip_cap", "limit": 1, "in_flight": 1}}`,
	})

	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+busy, map[string]any{"status": "in_review"}), "id", busy)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

	// The release wakes held runs; it does not admit or clear them. The hold
	// is cleared by the claim that admits the run.
	var marked bool
	var status string
	dbfx.QueryRow(t, `SELECT context ? 'wip_hold', status FROM agent_task_queue WHERE id = $1`, held).Scan(&marked, &status)
	if !marked || status != "queued" {
		t.Fatalf("held run after release: marked=%v status=%s, want marked and queued until a claim", marked, status)
	}
}
