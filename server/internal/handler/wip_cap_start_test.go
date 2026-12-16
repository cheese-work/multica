package handler

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12943: an agent's write that starts an unstarted issue is refused with
// 409 wip_full when its owner is at the per-owner cap. Members and system
// writers are never refused. Writes on started issues are never gated.

type wipStartFixture struct {
	agentID string
	taskID  string
	busy    string
}

// newWIPStartFixture gives a fresh agent one started issue and sets the owner
// cap to limit, so the agent is at the cap when limit is 1.
func newWIPStartFixture(t *testing.T, limit int) wipStartFixture {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	runtimeID := dbfx.Runtime(t, "wip-start-runtime-"+suffix, testutil.Cols{"visibility": "public"})
	agentID := dbfx.Agent(t, "wip-start-agent-"+suffix, runtimeID)
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('wip_cap', jsonb_build_object('limit', $2::int)) WHERE id = $1`, testWorkspaceID, limit)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings = settings - 'wip_cap' WHERE id = $1`, testWorkspaceID)
	})
	busy := dbfx.Issue(t, "busy", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": agentID})
	taskID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": busy, "status": "running"})
	dbfx.Exec(t, `UPDATE agent_task_queue SET originator_user_id = $2, accountable_user_id = $2, originator_source = 'comment_source' WHERE id = $1`, taskID, testUserID)
	return wipStartFixture{agentID: agentID, taskID: taskID, busy: busy}
}

func (f wipStartFixture) todo(t *testing.T, title string, over ...testutil.Cols) string {
	t.Helper()
	cols := testutil.Cols{"status": "todo", "assignee_type": "agent", "assignee_id": f.agentID}
	for _, o := range over {
		for k, v := range o {
			cols[k] = v
		}
	}
	return dbfx.Issue(t, title, cols)
}

func (f wipStartFixture) agentMove(issueID string, body map[string]any) *http.Request {
	return withURLParam(agentRequest(http.MethodPut, "/api/issues/"+issueID, body, f.agentID, f.taskID), "id", issueID)
}

func wipRow(t *testing.T, issueID string) (status string, stamped bool, owner string) {
	t.Helper()
	var ownerText *string
	dbfx.QueryRow(t, `SELECT status, wip_started_at IS NOT NULL, wip_owner_id::text FROM issue WHERE id = $1`, issueID).Scan(&status, &stamped, &ownerText)
	if ownerText != nil {
		owner = *ownerText
	}
	return
}

func TestAgentStartAtOwnerCapIsRefused(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	fresh := f.todo(t, "fresh")

	var got struct {
		Code string `json:"code"`
	}
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(fresh, map[string]any{"status": "in_progress"})).Want(http.StatusConflict).JSON(&got)
	if got.Code != "wip_full" {
		t.Fatalf("code = %q, want wip_full", got.Code)
	}
	status, stamped, _ := wipRow(t, fresh)
	if status != "todo" || stamped {
		t.Fatalf("refused start changed the row: status %s stamped %v", status, stamped)
	}
}

func TestMemberStartAtOwnerCapIsStampedAndCounted(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	fresh := f.todo(t, "fresh")

	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+fresh, map[string]any{"status": "in_progress"}), "id", fresh)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

	status, stamped, owner := wipRow(t, fresh)
	if status != "in_progress" || !stamped || owner != f.agentID {
		t.Fatalf("member start: status %s stamped %v owner %s, want in_progress, stamped, owner %s", status, stamped, owner, f.agentID)
	}
}

func TestAgentStartUnderCapIsStampedAndNoStartCounts(t *testing.T) {
	f := newWIPStartFixture(t, 2)
	first, second := f.todo(t, "first"), f.todo(t, "second")

	// A start that suppresses the run (multica issue update --no-start) is
	// still a start: stamped, and it takes the owner's second slot.
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(first, map[string]any{"status": "in_progress", "suppress_run": true})).Want(http.StatusOK)
	if status, stamped, owner := wipRow(t, first); status != "in_progress" || !stamped || owner != f.agentID {
		t.Fatalf("no-start move: status %s stamped %v owner %s", status, stamped, owner)
	}
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(second, map[string]any{"status": "in_progress"})).Want(http.StatusConflict)
}

func TestAgentMovesOfStartedIssuesAreNeverGated(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	// Review, a blocked wait and the way out at a full cap: the issue is already
	// stamped, so no start is being admitted.
	for _, status := range []string{"in_review", "blocked", "in_progress", "done"} {
		testutil.Call(t, testHandler.UpdateIssue, f.agentMove(f.busy, map[string]any{"status": status})).Want(http.StatusOK)
	}
	if _, stamped, _ := wipRow(t, f.busy); stamped {
		t.Fatal("done kept the start stamp")
	}
	// The slot is free again: the next start is admitted.
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(f.todo(t, "next"), map[string]any{"status": "in_progress"})).Want(http.StatusOK)
}

func TestAgentStartBypassesForUrgentAndAudits(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	urgent := f.todo(t, "urgent", testutil.Cols{"priority": "urgent"})
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(urgent, map[string]any{"status": "in_progress"})).Want(http.StatusOK)
	var n int
	dbfx.QueryRow(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'wip_cap_bypass'`, urgent).Scan(&n)
	if n != 1 {
		t.Fatalf("wip_cap_bypass rows = %d, want 1", n)
	}
}

func TestAgentStartWithCapOffIsNotGated(t *testing.T) {
	f := newWIPStartFixture(t, 0)
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(f.todo(t, "fresh"), map[string]any{"status": "in_progress"})).Want(http.StatusOK)
}

// Two starts of one owner at once take at most the slots that are free: the
// per-owner advisory lock makes the count and the stamp one step.
func TestConcurrentAgentStartsTakeOnlyFreeSlots(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := newWIPStartFixture(t, 2)
		a, b := f.todo(t, "race a"), f.todo(t, "race b")
		codes := make(chan int, 2)
		start := make(chan struct{})
		for _, id := range []string{a, b} {
			go func() {
				<-start
				w := testutil.Call(t, testHandler.UpdateIssue, f.agentMove(id, map[string]any{"status": "in_progress"}))
				codes <- w.Code
			}()
		}
		close(start)
		ok, full := 0, 0
		for i := 0; i < 2; i++ {
			switch code := <-codes; code {
			case http.StatusOK:
				ok++
			case http.StatusConflict:
				full++
			default:
				t.Fatalf("round %d: status %d", round, code)
			}
		}
		if ok != 1 || full != 1 {
			t.Fatalf("round %d: %d starts admitted and %d refused, want 1 and 1", round, ok, full)
		}
	}
}

// MUL-9501: enqueue locks the agent row, then the issue row. A start locks the
// issue row and must not wait for the agent row, or the two deadlock. Hold the
// agent row the way enqueue does, start an issue of that agent, then take the
// issue row as enqueue does; both must finish.
func TestAgentStartDoesNotWaitForTheAgentRow(t *testing.T) {
	f := newWIPStartFixture(t, 3)
	fresh := f.todo(t, "fresh")
	ctx := context.Background()

	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM agent WHERE id = $1 FOR UPDATE`, f.agentID); err != nil {
		t.Fatal(err)
	}

	done := make(chan int, 1)
	go func() {
		done <- testutil.Call(t, testHandler.UpdateIssue, f.agentMove(fresh, map[string]any{"status": "in_progress"})).Code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("start status %d, want 200", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start waited for the agent row lock held by an enqueue-style transaction")
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM issue WHERE id = $1 FOR KEY SHARE`, fresh); err != nil {
		t.Fatal(err)
	}
}

func (f wipStartFixture) agentRequest(method, path string, body any) *http.Request {
	return agentRequest(method, path, body, f.agentID, f.taskID)
}

// The priority the write leaves on the issue decides the urgent bypass, in both
// directions: promoting to urgent in the same write passes (audited);
// downgrading an urgent issue in the same write does not.
func TestAgentStartUsesThePriorityOfTheWrite(t *testing.T) {
	f := newWIPStartFixture(t, 1)

	promoted := f.todo(t, "promoted", testutil.Cols{"priority": "low"})
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(promoted, map[string]any{"status": "in_progress", "priority": "urgent"})).Want(http.StatusOK)
	var n int
	dbfx.QueryRow(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'wip_cap_bypass'`, promoted).Scan(&n)
	if n != 1 {
		t.Fatalf("promoted to urgent: wip_cap_bypass rows = %d, want 1", n)
	}

	downgraded := f.todo(t, "downgraded", testutil.Cols{"priority": "urgent"})
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(downgraded, map[string]any{"status": "in_progress", "priority": "low"})).Want(http.StatusConflict)
	if status, stamped, _ := wipRow(t, downgraded); status != "todo" || stamped {
		t.Fatalf("refused start changed the row: status %s stamped %v", status, stamped)
	}
	dbfx.QueryRow(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'wip_cap_bypass'`, downgraded).Scan(&n)
	if n != 0 {
		t.Fatalf("downgraded: wip_cap_bypass rows = %d, want 0", n)
	}
}

// The owner is the assignee the write leaves: clearing the assignee in the
// start makes it ownerless (not refused, not counted); leaving it alone keeps
// the old owner and the cap applies.
func TestAgentStartOwnerIsTheAssigneeTheWriteLeaves(t *testing.T) {
	f := newWIPStartFixture(t, 1)

	cleared := f.todo(t, "cleared")
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(cleared, map[string]any{"status": "in_progress", "assignee_type": nil, "assignee_id": nil})).Want(http.StatusOK)
	if status, stamped, owner := wipRow(t, cleared); status != "in_progress" || !stamped || owner != "" {
		t.Fatalf("ownerless start: status %s stamped %v owner %q, want in_progress, stamped, no owner", status, stamped, owner)
	}

	kept := f.todo(t, "kept")
	testutil.Call(t, testHandler.UpdateIssue, f.agentMove(kept, map[string]any{"status": "in_progress"})).Want(http.StatusConflict)
}

// The batch endpoint skips a refused start with code wip_full and writes
// nothing for it; the issue under the cap in the same batch is still written.
func TestBatchStartAtOwnerCapIsSkipped(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	refused := f.todo(t, "refused")
	req := f.agentRequest(http.MethodPost, "/api/issues/batch?workspace_id="+testWorkspaceID, map[string]any{
		"issue_ids": []string{refused}, "updates": map[string]any{"status": "in_progress"},
	})
	var out struct {
		Results []struct {
			IssueID string `json:"issue_id"`
			Outcome string `json:"outcome"`
			Code    string `json:"code"`
		} `json:"results"`
	}
	testutil.Call(t, testHandler.BatchUpdateIssues, req).Want(http.StatusOK).JSON(&out)
	if len(out.Results) != 1 || out.Results[0].Outcome != "skipped" || out.Results[0].Code != "wip_full" {
		t.Fatalf("results = %+v, want one skipped wip_full", out.Results)
	}
	if status, stamped, _ := wipRow(t, refused); status != "todo" || stamped {
		t.Fatalf("skipped start changed the row: status %s stamped %v", status, stamped)
	}
}

// The route endpoint answers a refused start with 409 wip_full and leaves the
// row unchanged.
func TestRouteStartAtOwnerCapIsRefused(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	refused := f.todo(t, "refused")
	req := withURLParam(f.agentRequest(http.MethodPost, "/api/issues/"+refused+"/route", map[string]any{
		"status": "in_progress", "reason": "start", "confidence": 0.9,
	}), "id", refused)
	var got struct {
		Code string `json:"code"`
	}
	testutil.Call(t, testHandler.RouteIssue, req).Want(http.StatusConflict).JSON(&got)
	if got.Code != "wip_full" {
		t.Fatalf("code = %q, want wip_full", got.Code)
	}
	if status, stamped, _ := wipRow(t, refused); status != "todo" || stamped {
		t.Fatalf("refused route changed the row: status %s stamped %v", status, stamped)
	}
}

// An agent that creates an issue directly in a started status is a start too:
// it takes the assignee's slot, so the cap gates it like a status move.
func (f wipStartFixture) agentCreate(title, status string, over map[string]any) *http.Request {
	body := map[string]any{"title": title, "status": status, "assignee_type": "agent", "assignee_id": f.agentID}
	for k, v := range over {
		body[k] = v
	}
	return f.agentRequest(http.MethodPost, "/api/issues?workspace_id="+testWorkspaceID, body)
}

func issuesTitled(t *testing.T, title string) int {
	t.Helper()
	var n int
	dbfx.QueryRow(t, `SELECT count(*) FROM issue WHERE workspace_id = $1 AND title = $2`, testWorkspaceID, title).Scan(&n)
	return n
}

func TestAgentCreateInStartedStatusAtOwnerCapIsRefused(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	for _, status := range []string{"in_progress", "in_review", "blocked"} {
		title := "created-" + status + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		var got struct {
			Code string `json:"code"`
		}
		testutil.Call(t, testHandler.CreateIssue, f.agentCreate(title, status, nil)).Want(http.StatusConflict).JSON(&got)
		if got.Code != "wip_full" {
			t.Fatalf("%s: code = %q, want wip_full", status, got.Code)
		}
		if n := issuesTitled(t, title); n != 0 {
			t.Fatalf("%s: refused create left %d rows", status, n)
		}
	}
}

func TestAgentCreateInUnstartedStatusAtOwnerCapIsNotGated(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	for _, status := range []string{"todo", "backlog"} {
		testutil.Call(t, testHandler.CreateIssue, f.agentCreate("unstarted-"+status+"-"+strconv.FormatInt(time.Now().UnixNano(), 36), status, nil)).Want(http.StatusCreated)
	}
}

func TestAgentCreateInStartedStatusUnderCapIsStampedAndTakesTheSlot(t *testing.T) {
	f := newWIPStartFixture(t, 2)
	title := "under-cap-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	var created struct {
		ID string `json:"id"`
	}
	testutil.Call(t, testHandler.CreateIssue, f.agentCreate(title, "in_progress", nil)).Want(http.StatusCreated).JSON(&created)
	if status, stamped, owner := wipRow(t, created.ID); status != "in_progress" || !stamped || owner != f.agentID {
		t.Fatalf("created start: status %s stamped %v owner %s, want in_progress, stamped, owner %s", status, stamped, owner, f.agentID)
	}
	// The owner now holds both slots: the next created start is refused.
	testutil.Call(t, testHandler.CreateIssue, f.agentCreate("over-cap-"+title, "in_progress", nil)).Want(http.StatusConflict)
}

func TestAgentCreateInStartedStatusBypassesForUrgentAndAudits(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	var created struct {
		ID string `json:"id"`
	}
	testutil.Call(t, testHandler.CreateIssue, f.agentCreate("urgent-create-"+strconv.FormatInt(time.Now().UnixNano(), 36), "in_progress", map[string]any{"priority": "urgent"})).Want(http.StatusCreated).JSON(&created)
	var n int
	dbfx.QueryRow(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'wip_cap_bypass'`, created.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("wip_cap_bypass rows = %d, want 1", n)
	}
}

func TestMemberCreateInStartedStatusAtOwnerCapIsStampedAndCounted(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	var created struct {
		ID string `json:"id"`
	}
	req := newRequest(http.MethodPost, "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "member-create-" + strconv.FormatInt(time.Now().UnixNano(), 36), "status": "in_progress",
		"assignee_type": "agent", "assignee_id": f.agentID,
	})
	testutil.Call(t, testHandler.CreateIssue, req).Want(http.StatusCreated).JSON(&created)
	if status, stamped, owner := wipRow(t, created.ID); status != "in_progress" || !stamped || owner != f.agentID {
		t.Fatalf("member create: status %s stamped %v owner %s", status, stamped, owner)
	}
}
