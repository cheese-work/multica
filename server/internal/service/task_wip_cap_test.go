package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12093: workspace in_progress WIP cap, enforced at claim time on the todo
// path only. The cap lives in workspace.settings.wip_cap; absent or limit 0
// means off, so a fresh workspace behaves as before.

type wipFixture struct {
	*claimDecisionFixture
}

func newWIPFixture(t *testing.T, settings string) *wipFixture {
	t.Helper()
	f := &wipFixture{newClaimDecisionFixture(t, 10)}
	f.setSettings(t, settings)
	return f
}

func (f *wipFixture) setSettings(t *testing.T, settings string) {
	t.Helper()
	f.fx.Exec(t, `UPDATE workspace SET settings = $2::jsonb WHERE id = $1`, f.fx.WorkspaceID, settings)
}

// issue makes an issue in the given status; its task (when status is not "")
// is queued on the fixture agent with the given priority.
func (f *wipFixture) issue(t *testing.T, title, status string) string {
	t.Helper()
	return f.fx.Issue(t, title, testutil.Cols{"status": status})
}

func (f *wipFixture) task(t *testing.T, issueID, status string, prio int) string {
	t.Helper()
	return f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issueID, "status": status, "priority": prio,
	})
}

func (f *wipFixture) claim(t *testing.T) string {
	t.Helper()
	got, err := f.svc.ClaimTaskForRuntime(context.Background(), f.runtimeID)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		return ""
	}
	return util.UUIDToString(got.ID)
}

func (f *wipFixture) holdMarker(t *testing.T, taskID string) map[string]any {
	t.Helper()
	var raw []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT context->'wip_hold' FROM agent_task_queue WHERE id = $1`, taskID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("wip_hold %s: %v", raw, err)
	}
	return m
}

func (f *wipFixture) activityCount(t *testing.T, issueID, action string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = $2`, issueID, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const wipCap1 = `{"wip_cap": {"limit": 1}}`

func TestWIPCapOffByDefault(t *testing.T) {
	for _, settings := range []string{`{}`, `{"wip_cap": {"limit": 0}}`} {
		f := newWIPFixture(t, settings)
		f.issue(t, "busy", "in_progress")
		f.issue(t, "busy 2", "in_progress")
		queued := f.task(t, f.issue(t, "fresh", "todo"), "queued", 2)
		if got := f.claim(t); got != queued {
			t.Fatalf("settings %s: claimed %q, want %s", settings, got, queued)
		}
	}
}

func TestWIPCapHoldsTodoPathAtCap(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	held := f.task(t, f.issue(t, "fresh", "todo"), "queued", 2)

	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q at the cap, want the todo task held", got)
	}
	m := f.holdMarker(t, held)
	if m == nil {
		t.Fatal("held task has no context.wip_hold marker")
	}
	if m["reason"] != "wip_cap" || m["limit"] != float64(1) || m["in_flight"] != float64(1) {
		t.Fatalf("wip_hold = %v, want reason wip_cap limit 1 in_flight 1", m)
	}
}

func TestWIPCapLeavesOtherEntryPathsAlone(t *testing.T) {
	// Slice 1 gates only the todo path; continuation of started work and the
	// other entry statuses are CHE-12167.
	for _, status := range []string{"in_progress", "agent_review", "blocked", "need_decision"} {
		f := newWIPFixture(t, wipCap1)
		f.issue(t, "busy", "in_progress")
		queued := f.task(t, f.issue(t, "work", status), "queued", 2)
		if got := f.claim(t); got != queued {
			t.Fatalf("status %s: claimed %q at the cap, want %s", status, got, queued)
		}
	}
}

func TestWIPCapCountsAdmittedTodoRuns(t *testing.T) {
	// A claimed todo run has not moved its issue to in_progress yet, but it
	// already holds a slot; otherwise two claims in a row would both pass.
	f := newWIPFixture(t, wipCap1)
	first := f.task(t, f.issue(t, "first", "todo"), "queued", 2)
	second := f.task(t, f.issue(t, "second", "todo"), "queued", 2)
	if got := f.claim(t); got != first {
		t.Fatalf("claimed %q, want first %s", got, first)
	}
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q past the cap (second %s)", got, second)
	}
}

func TestWIPCapExcludesPassiveCoordinators(t *testing.T) {
	setup := func(settings string) (*wipFixture, string) {
		f := newWIPFixture(t, settings)
		parent := f.issue(t, "plan(x): coordinator", "in_progress")
		f.fx.Issue(t, "open child", testutil.Cols{"status": "in_progress", "parent_issue_id": parent})
		// the child holds the only slot's worth of work; the parent is passive.
		f.fx.Exec(t, `UPDATE issue SET status = 'backlog' WHERE parent_issue_id = $1`, parent)
		fresh := f.issue(t, "fresh", "todo")
		queued := f.task(t, fresh, "queued", 2)
		return f, queued
	}
	t.Run("excluded by default", func(t *testing.T) {
		f, queued := setup(wipCap1)
		if got := f.claim(t); got != queued {
			t.Fatalf("claimed %q, want %s: a passive coordinator must not hold a slot", got, queued)
		}
	})
	t.Run("counted when exclusion is off", func(t *testing.T) {
		f, queued := setup(`{"wip_cap": {"limit": 1, "exclude_coordinators": false}}`)
		if got := f.claim(t); got != "" {
			t.Fatalf("claimed %q, want hold (task %s)", got, queued)
		}
	})
	t.Run("a coordinator with a live run still counts", func(t *testing.T) {
		f := newWIPFixture(t, wipCap1)
		parent := f.issue(t, "plan(x): coordinator", "in_progress")
		f.fx.Issue(t, "open child", testutil.Cols{"status": "backlog", "parent_issue_id": parent})
		f.task(t, parent, "running", 2)
		queued := f.task(t, f.issue(t, "fresh", "todo"), "queued", 2)
		if got := f.claim(t); got != "" {
			t.Fatalf("claimed %q, want hold (task %s)", got, queued)
		}
	})
	t.Run("an in_progress issue with no open children counts", func(t *testing.T) {
		f := newWIPFixture(t, wipCap1)
		parent := f.issue(t, "leaf", "in_progress")
		f.fx.Issue(t, "closed child", testutil.Cols{"status": "done", "parent_issue_id": parent})
		queued := f.task(t, f.issue(t, "fresh", "todo"), "queued", 2)
		if got := f.claim(t); got != "" {
			t.Fatalf("claimed %q, want hold (task %s)", got, queued)
		}
	})
}

func TestWIPCapUrgentBypassIsAudited(t *testing.T) {
	t.Run("urgent admitted past the cap with an audit row", func(t *testing.T) {
		f := newWIPFixture(t, wipCap1)
		f.issue(t, "busy", "in_progress")
		urgentIssue := f.issue(t, "urgent", "todo")
		urgent := f.task(t, urgentIssue, "queued", 4)
		if got := f.claim(t); got != urgent {
			t.Fatalf("claimed %q, want urgent %s", got, urgent)
		}
		if n := f.activityCount(t, urgentIssue, "wip_cap_bypass"); n != 1 {
			t.Fatalf("wip_cap_bypass audit rows = %d, want 1", n)
		}
	})
	t.Run("urgent under the cap is not a bypass", func(t *testing.T) {
		f := newWIPFixture(t, wipCap1)
		urgentIssue := f.issue(t, "urgent", "todo")
		f.task(t, urgentIssue, "queued", 4)
		if f.claim(t) == "" {
			t.Fatal("urgent under the cap was not claimed")
		}
		if n := f.activityCount(t, urgentIssue, "wip_cap_bypass"); n != 0 {
			t.Fatalf("audit rows = %d for an in-cap claim, want 0", n)
		}
	})
	t.Run("bypass off holds urgent too", func(t *testing.T) {
		f := newWIPFixture(t, `{"wip_cap": {"limit": 1, "urgent_bypass": false}}`)
		f.issue(t, "busy", "in_progress")
		urgent := f.task(t, f.issue(t, "urgent", "todo"), "queued", 4)
		if got := f.claim(t); got != "" {
			t.Fatalf("claimed %q, want urgent %s held", got, urgent)
		}
	})
}

func TestWIPCapAutoReleaseOnLeavingInProgress(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	busy := f.issue(t, "busy", "in_progress")
	low := f.task(t, f.issue(t, "low", "todo"), "queued", 1)
	older := f.task(t, f.issue(t, "older", "todo"), "queued", 3)
	newer := f.task(t, f.issue(t, "newer", "todo"), "queued", 3)

	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q at the cap", got)
	}
	for _, id := range []string{low, older, newer} {
		if f.holdMarker(t, id) == nil {
			t.Fatalf("task %s has no wip_hold marker", id)
		}
	}

	// busy leaves in_progress: the release wakes the held runs in admission
	// order. It does not admit or clear anything; the next claim does.
	f.fx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, busy)
	woken, err := f.svc.ReleaseWIPHeld(context.Background(), util.MustParseUUID(f.fx.WorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	if len(woken) != 3 || util.UUIDToString(woken[0].ID) != older || util.UUIDToString(woken[1].ID) != newer || util.UUIDToString(woken[2].ID) != low {
		t.Fatalf("woke %v, want older, newer, low in admission order", woken)
	}
	for _, id := range []string{low, older, newer} {
		if f.holdMarker(t, id) == nil {
			t.Fatalf("release cleared the hold of %s; only the claim may", id)
		}
	}

	// The claim admits exactly one run: the highest priority, oldest first.
	if got := f.claim(t); got != older {
		t.Fatalf("claimed %q after release, want %s", got, older)
	}
	if f.holdMarker(t, older) != nil {
		t.Fatal("claimed task still carries wip_hold")
	}
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q, the freed slot is already used", got)
	}
	if f.holdMarker(t, newer) == nil || f.holdMarker(t, low) == nil {
		t.Fatal("tasks still waiting must keep their wip_hold marker")
	}
}

func TestWIPCapReleaseDoesNotAdmitWhenStillFull(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	held := f.task(t, f.issue(t, "fresh", "todo"), "queued", 2)
	f.claim(t)
	if _, err := f.svc.ReleaseWIPHeld(context.Background(), util.MustParseUUID(f.fx.WorkspaceID)); err != nil {
		t.Fatal(err)
	}
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q with no free slot", got)
	}
	if f.holdMarker(t, held) == nil {
		t.Fatal("marker cleared with no free slot")
	}
}

// taskOn queues a todo-path run for another agent on another runtime.
func (f *wipFixture) taskOn(t *testing.T, agentID, runtimeID, issueID string, prio int) string {
	t.Helper()
	return f.fx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "queued", "priority": prio,
	})
}

func (f *wipFixture) claimOn(t *testing.T, runtimeID pgtype.UUID) string {
	t.Helper()
	got, err := f.svc.ClaimTaskForRuntime(context.Background(), runtimeID)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		return ""
	}
	return util.UUIDToString(got.ID)
}

// A held run on one runtime is admitted before a lower-priority run that
// another runtime polls first, once the slot frees (FIFO across runtimes).
func TestWIPCapFIFOAcrossRuntimes(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	busy := f.issue(t, "busy", "in_progress")
	runtimeB := f.fx.Runtime(t, "wip-runtime-b", testutil.Cols{"visibility": "public"})
	agentB := f.fx.Agent(t, "wip-agent-b", runtimeB)
	high := f.task(t, f.issue(t, "high", "todo"), "queued", 3)
	low := f.taskOn(t, agentB, runtimeB, f.issue(t, "low", "todo"), 1)

	if got := f.claim(t); got != "" {
		t.Fatalf("runtime A claimed %q at the cap", got)
	}
	if f.holdMarker(t, high) == nil {
		t.Fatal("high-priority run was not held on runtime A")
	}

	f.fx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, busy)
	if got := f.claimOn(t, util.MustParseUUID(runtimeB)); got != "" {
		t.Fatalf("runtime B claimed %q ahead of the held run %s", got, high)
	}
	if got := f.claim(t); got != high {
		t.Fatalf("runtime A claimed %q, want the held run %s", got, high)
	}
	if got := f.claimOn(t, util.MustParseUUID(runtimeB)); got != "" {
		t.Fatalf("runtime B claimed %q past the cap (low %s)", got, low)
	}
}

// A hold older than the FIFO window no longer orders other runs, so one stale
// hold cannot starve the workspace.
func TestWIPCapStaleHoldDoesNotOrder(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	busy := f.issue(t, "busy", "in_progress")
	runtimeB := f.fx.Runtime(t, "wip-runtime-b", testutil.Cols{"visibility": "public"})
	agentB := f.fx.Agent(t, "wip-agent-b", runtimeB)
	stale := f.task(t, f.issue(t, "stale", "todo"), "queued", 3)
	fresh := f.taskOn(t, agentB, runtimeB, f.issue(t, "fresh", "todo"), 1)
	f.claim(t)
	// Held for longer than the FIFO window: it must stop ordering fresh work.
	f.fx.Exec(t, `UPDATE agent_task_queue SET context = jsonb_set(context, '{wip_hold,since}', '"2020-01-01T00:00:00Z"') WHERE id = $1`, stale)
	f.fx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, busy)
	if got := f.claimOn(t, util.MustParseUUID(runtimeB)); got != fresh {
		t.Fatalf("runtime B claimed %q, want %s: a stale hold must not hold back fresh work", got, fresh)
	}
}

// Project cap: a full project holds its own todo runs even when the workspace
// has room; another project is not held by it.
func TestWIPCapProjectLimitHoldsOwnProject(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	capped := f.fx.Project(t, "capped", testutil.Cols{"wip_limit": 1})
	other := f.fx.Project(t, "other")
	f.fx.Issue(t, "busy in capped", testutil.Cols{"status": "in_progress", "project_id": capped})
	held := f.task(t, f.fx.Issue(t, "fresh in capped", testutil.Cols{"status": "todo", "project_id": capped}), "queued", 2)
	free := f.task(t, f.fx.Issue(t, "fresh elsewhere", testutil.Cols{"status": "todo", "project_id": other}), "queued", 1)

	if got := f.claim(t); got != free {
		t.Fatalf("claimed %q, want the run in the other project %s", got, free)
	}
	if f.holdMarker(t, held) == nil {
		t.Fatal("run in the full project was not held")
	}
}

// Both caps must admit: a project with room is still held by a full workspace cap.
func TestWIPCapWorkspaceAndProjectBothApply(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	roomy := f.fx.Project(t, "roomy", testutil.Cols{"wip_limit": 5})
	f.issue(t, "busy", "in_progress")
	held := f.task(t, f.fx.Issue(t, "fresh", testutil.Cols{"status": "todo", "project_id": roomy}), "queued", 2)
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q past the workspace cap (task %s)", got, held)
	}
}

// A held run of a full project does not hold back a run of another project.
func TestWIPCapHeldFullProjectDoesNotBlockOthers(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	capped := f.fx.Project(t, "capped", testutil.Cols{"wip_limit": 1})
	other := f.fx.Project(t, "other")
	f.fx.Issue(t, "busy in capped", testutil.Cols{"status": "in_progress", "project_id": capped})
	f.task(t, f.fx.Issue(t, "held in capped", testutil.Cols{"status": "todo", "project_id": capped}), "queued", 3)
	free := f.task(t, f.fx.Issue(t, "other", testutil.Cols{"status": "todo", "project_id": other}), "queued", 1)
	if got := f.claim(t); got != free {
		t.Fatalf("claimed %q, want %s: a held run in a full project must not order others", got, free)
	}
}

// A todo run whose issue blocks open work is admitted past the cap regardless
// of urgency, and audited as unblocks_open_work (CHE-12093 review).
func TestWIPCapUnblockingRunBypassIsAudited(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	prereq := f.issue(t, "prerequisite", "todo")
	blocked := f.issue(t, "blocked work", "todo")
	f.fx.Exec(t, `INSERT INTO issue_blocker (workspace_id, issue_id, blocker_issue_id, created_by_type, created_by_id)
		VALUES ($1, $2, $3, 'member', $1)`, f.fx.WorkspaceID, blocked, prereq)
	prereqTask := f.task(t, prereq, "queued", 2)
	f.task(t, blocked, "queued", 2)

	if got := f.claim(t); got != prereqTask {
		t.Fatalf("claimed %q, want the prerequisite run %s admitted past the cap", got, prereqTask)
	}
	if n := f.activityCount(t, prereq, "wip_cap_bypass"); n != 1 {
		t.Fatalf("wip_cap_bypass audit rows = %d, want 1", n)
	}
}

// A status write that no handler hook sees (SQL, a scheduler) frees a slot
// without calling ReleaseWIPHeld. Admission is decided at claim, so the next
// poll still starts the held run.
func TestWIPCapSlotFreedByAnyWriterIsClaimed(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	busy := f.issue(t, "busy", "in_progress")
	first := f.task(t, f.issue(t, "first", "todo"), "queued", 3)
	second := f.task(t, f.issue(t, "second", "todo"), "queued", 2)
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q at the cap", got)
	}
	f.fx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, busy)
	if got := f.claim(t); got != first {
		t.Fatalf("claimed %q after the slot freed, want %s", got, first)
	}
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q past the cap (second %s)", got, second)
	}
}
