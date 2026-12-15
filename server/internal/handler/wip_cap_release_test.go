package handler

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12093 / CHE-12943: every exit from the started lifecycle category frees
// the owner's slot and wakes the runs the WIP cap holds; a move between started
// statuses (review, decision) keeps the slot and wakes nothing. The tests drive
// the real writers (handlers, service methods) against Postgres and assert the
// runtime wake the held run's runtime receives. The wake does not admit or
// clear the hold: the claim does.

var registerWIPRelease sync.Once

// wipHold creates an in-progress issue and fills a per-owner cap of 1 with it
// (see wipHoldFor).
func wipHold(t *testing.T, busyStatus string) (busy, runtimeID, heldTask string, wakes *terminalWakeupRecorder) {
	t.Helper()
	busy = dbfx.Issue(t, "busy", testutil.Cols{"status": busyStatus})
	runtimeID, heldTask, wakes = wipHoldFor(t, busy)
	return busy, runtimeID, heldTask, wakes
}

// wipHoldFor starts busy again for a new agent (it is assigned before the
// start, so the stamp names the agent), sets the per-owner cap to 1 so that
// issue fills it, and queues one run of the agent's on a todo issue. It checks
// the cap is really on (one occupied slot) and that a claim holds the queued
// run. It returns that runtime and task id, and swaps in a recording wakeup.
func wipHoldFor(t *testing.T, busy string) (runtimeID, heldTask string, wakes *terminalWakeupRecorder) {
	t.Helper()
	registerWIPRelease.Do(func() { testHandler.RegisterWIPCapRelease(testHandler.Bus) })
	runtimeID = dbfx.Runtime(t, "wip-release-runtime", testutil.Cols{"visibility": "public"})
	agent := dbfx.Agent(t, "wip-release-agent", runtimeID)
	dbfx.Exec(t, `UPDATE issue SET status = 'todo' WHERE id = $1`, busy)
	dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2, status = 'in_progress' WHERE id = $1`, busy, agent)
	inFlight, err := testHandler.Queries.CountWIPInFlight(context.Background(), db.CountWIPInFlightParams{WorkspaceID: util.MustParseUUID(testWorkspaceID), OwnerID: util.MustParseUUID(agent)})
	if err != nil {
		t.Fatal(err)
	}
	if inFlight != 1 {
		t.Fatalf("owner has %d occupied slots, want 1: the stamp must name the agent", inFlight)
	}
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('wip_cap', jsonb_build_object('limit', 1, 'exclude_coordinators', false)) WHERE id = $1`, testWorkspaceID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings = settings - 'wip_cap' WHERE id = $1`, testWorkspaceID)
	})
	heldIssue := dbfx.Issue(t, "held", testutil.Cols{"status": "todo", "assignee_type": "agent", "assignee_id": agent})
	heldTask = dbfx.Task(t, agent, testutil.Cols{"runtime_id": runtimeID, "issue_id": heldIssue})
	if claimed, err := testHandler.TaskService.ClaimTaskForRuntime(context.Background(), util.MustParseUUID(runtimeID)); err != nil || claimed != nil {
		t.Fatalf("claim at the cap = %v, %v; want the queued run held", claimed, err)
	}
	var held bool
	dbfx.QueryRow(t, `SELECT context ? 'wip_hold' FROM agent_task_queue WHERE id = $1`, heldTask).Scan(&held)
	if !held {
		t.Fatal("the claim at the cap did not mark the run held")
	}
	wakes = &terminalWakeupRecorder{}
	previous := testHandler.TaskService.Wakeup
	testHandler.TaskService.Wakeup = wakes
	t.Cleanup(func() { testHandler.TaskService.Wakeup = previous })
	return runtimeID, heldTask, wakes
}

func (r *terminalWakeupRecorder) wokeHeld(runtimeID, taskID string) bool {
	for _, call := range r.calls {
		if call.runtimeID == runtimeID && call.taskID == taskID {
			return true
		}
	}
	return false
}

func requireWIPWake(t *testing.T, wakes *terminalWakeupRecorder, runtimeID, heldTask string) {
	t.Helper()
	if !wakes.wokeHeld(runtimeID, heldTask) {
		t.Fatalf("no wake for held run %s on runtime %s; wakes = %#v", heldTask, runtimeID, wakes.calls)
	}
	// The wake never admits or clears: only a claim does.
	var marked bool
	var status string
	dbfx.QueryRow(t, `SELECT context ? 'wip_hold', status FROM agent_task_queue WHERE id = $1`, heldTask).Scan(&marked, &status)
	if !marked || status != "queued" {
		t.Fatalf("held run after wake: marked=%v status=%s, want marked and queued until a claim", marked, status)
	}
}

func TestUpdateIssueLeavingStartedWakesHeldRun(t *testing.T) {
	busy, runtimeID, held, wakes := wipHold(t, "in_progress")

	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+busy, map[string]any{"status": "done"}), "id", busy)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

	requireWIPWake(t, wakes, runtimeID, held)
}

func TestIssueMovesThatKeepTheSlotDoNotWakeHeldRun(t *testing.T) {
	busy, runtimeID, held, wakes := wipHold(t, "in_progress")

	// A rename, a move into review and a start from todo free no slot: the
	// stamp stays through review.
	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+busy, map[string]any{"title": "renamed"}), "id", busy)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
	req = withURLParam(newRequest(http.MethodPut, "/api/issues/"+busy, map[string]any{"status": "in_review"}), "id", busy)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
	idle := dbfx.Issue(t, "idle", testutil.Cols{"status": "todo"})
	req = withURLParam(newRequest(http.MethodPut, "/api/issues/"+idle, map[string]any{"status": "in_progress"}), "id", idle)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

	if wakes.wokeHeld(runtimeID, held) {
		t.Fatalf("held run woken without a slot freeing: %#v", wakes.calls)
	}
}

func TestDeletingInProgressIssueWakesHeldRun(t *testing.T) {
	busy, runtimeID, held, wakes := wipHold(t, "in_progress")

	req := withURLParam(newRequest(http.MethodDelete, "/api/issues/"+busy, nil), "id", busy)
	testutil.Call(t, testHandler.DeleteIssue, req).Want(http.StatusNoContent)

	requireWIPWake(t, wakes, runtimeID, held)
}

// The workflow remap and quick move publish snapshots with no prev_status.
func TestSnapshotPublishWakesHeldRun(t *testing.T) {
	busy, runtimeID, held, wakes := wipHold(t, "in_progress")
	dbfx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, busy)
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(busy))
	if err != nil {
		t.Fatal(err)
	}

	testHandler.publishIssueSnapshots(context.Background(), []db.Issue{issue}, "member", testUserID)

	requireWIPWake(t, wakes, runtimeID, held)
}

// A failed run resets its in_progress issue to todo in the background.
func TestFailedTaskResetWakesHeldRun(t *testing.T) {
	busy, runtimeID, held, wakes := wipHold(t, "in_progress")
	agent := dbfx.Agent(t, "wip-release-failing-agent", runtimeID)
	failedID := dbfx.Task(t, agent, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": busy, "status": "failed",
		"error": "boom", "failure_reason": "agent_error.process_failure", "completed_at": "now()",
	})
	failed, err := testHandler.Queries.GetAgentTask(context.Background(), parseUUID(failedID))
	if err != nil {
		t.Fatal(err)
	}

	testHandler.TaskService.HandleFailedTasks(context.Background(), []db.AgentTaskQueue{failed})

	var status string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, busy).Scan(&status)
	if status == "in_progress" {
		t.Skipf("failed run was retried, not reset (status %s); retry keeps the slot", status)
	}
	requireWIPWake(t, wakes, runtimeID, held)
}

// A Qoder run's completion moves its in_progress issue to in_review: the issue
// is still started, so the owner keeps its slot and nothing is woken.
func TestQoderCompletionKeepsTheSlot(t *testing.T) {
	busy, runtimeID, held, wakes := wipHold(t, "in_progress")
	qoderRuntime := dbfx.Runtime(t, "wip-release-qoder-runtime", testutil.Cols{"provider": "qoder_cloud", "visibility": "public"})
	agent := dbfx.Agent(t, "wip-release-qoder-agent", qoderRuntime)
	dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, busy, agent)
	var revision int64
	dbfx.QueryRow(t, `SELECT revision FROM issue WHERE id = $1`, busy).Scan(&revision)
	running := dbfx.Task(t, agent, testutil.Cols{
		"runtime_id": qoderRuntime, "issue_id": busy, "status": "running",
		"context": fmt.Sprintf(`{"qoder_issue_revision": %d}`, revision),
	})

	if _, err := testHandler.TaskService.CompleteTask(context.Background(), parseUUID(running), []byte(`{"output":"done"}`), "", "", "", false, "", ""); err != nil {
		t.Fatal(err)
	}

	var status string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, busy).Scan(&status)
	if status == "in_progress" {
		t.Fatalf("qoder completion left the issue in_progress")
	}
	if wakes.wokeHeld(runtimeID, held) {
		t.Fatalf("held run woken while the issue stays started: %#v", wakes.calls)
	}
	var stamped bool
	dbfx.QueryRow(t, `SELECT wip_started_at IS NOT NULL FROM issue WHERE id = $1`, busy).Scan(&stamped)
	if !stamped {
		t.Fatal("review dropped the owner's start stamp")
	}
}

// A decision request parks its in_progress issue in need_decision: still
// started, so the slot is kept and nothing is woken.
func TestDecisionParkKeepsTheSlot(t *testing.T) {
	fixture := newParkFixture(t)
	runtimeID, held, wakes := wipHoldFor(t, fixture.issueID)

	testutil.Call(t, testHandler.RequestDecision, fixture.apiRequest()).Want(http.StatusCreated)

	if status, _, _ := fixture.state(t); status != "need_decision" {
		t.Fatalf("status = %q, want need_decision", status)
	}
	if wakes.wokeHeld(runtimeID, held) {
		t.Fatalf("held run woken while the issue stays started: %#v", wakes.calls)
	}
}
