package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12093 / CHE-12943: per-owner WIP cap, enforced at claim time on runs of
// unstarted issues only. The cap lives in workspace.settings.wip_cap; absent or
// limit 0 means off, so a fresh workspace behaves as before. An issue counts
// against its owner (the assignee agent when it was started) from the start
// stamp the issue_wip_stamp trigger writes.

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
	return f.owned(t, title, testutil.Cols{"status": status})
}

// owned makes an issue assigned to the fixture agent, which owns it once started.
func (f *wipFixture) owned(t *testing.T, title string, cols testutil.Cols) string {
	t.Helper()
	cols["assignee_type"] = "agent"
	cols["assignee_id"] = util.UUIDToString(f.agentID)
	return f.fx.Issue(t, title, cols)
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
	// Only runs of unstarted issues are held. Reviews, merges, decision resumes
	// and handoffs run on started issues and are never gated.
	for _, status := range []string{"in_progress", "in_review", "agent_review", "blocked", "need_decision"} {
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

// The cap is per owner: another agent's started issues do not hold this agent's
// runs, and this agent's held runs do not hold the other agent's.
func TestWIPCapOwnersAreIndependent(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	runtimeB := f.fx.Runtime(t, "wip-runtime-b", testutil.Cols{"visibility": "public"})
	agentB := f.fx.Agent(t, "wip-agent-b", runtimeB)
	f.issue(t, "busy of A", "in_progress")
	held := f.task(t, f.issue(t, "fresh of A", "todo"), "queued", 3)
	free := f.taskOn(t, agentB, runtimeB, f.fx.Issue(t, "fresh of B", testutil.Cols{
		"status": "todo", "assignee_type": "agent", "assignee_id": agentB,
	}), 1)

	if got := f.claim(t); got != "" {
		t.Fatalf("agent A claimed %q at its cap", got)
	}
	if f.holdMarker(t, held) == nil {
		t.Fatal("agent A's run was not held")
	}
	if got := f.claimOn(t, util.MustParseUUID(runtimeB)); got != free {
		t.Fatalf("agent B claimed %q, want %s: A's started issue must not count against B", got, free)
	}
}

// Project cap: a full project holds its own todo runs even when the workspace
// has room; another project is not held by it.
func TestWIPCapProjectLimitHoldsOwnProject(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	capped := f.fx.Project(t, "capped", testutil.Cols{"wip_limit": 1})
	other := f.fx.Project(t, "other")
	f.owned(t, "busy in capped", testutil.Cols{"status": "in_progress", "project_id": capped})
	held := f.task(t, f.owned(t, "fresh in capped", testutil.Cols{"status": "todo", "project_id": capped}), "queued", 2)
	free := f.task(t, f.owned(t, "fresh elsewhere", testutil.Cols{"status": "todo", "project_id": other}), "queued", 1)

	if got := f.claim(t); got != free {
		t.Fatalf("claimed %q, want the run in the other project %s", got, free)
	}
	if f.holdMarker(t, held) == nil {
		t.Fatal("run in the full project was not held")
	}
}

// Both caps must admit: a project with room is still held by a full owner cap.
func TestWIPCapOwnerAndProjectBothApply(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	roomy := f.fx.Project(t, "roomy", testutil.Cols{"wip_limit": 5})
	f.issue(t, "busy", "in_progress")
	held := f.task(t, f.owned(t, "fresh", testutil.Cols{"status": "todo", "project_id": roomy}), "queued", 2)
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q past the owner cap (task %s)", got, held)
	}
}

// A held run of a full project does not hold back a run of another project.
func TestWIPCapHeldFullProjectDoesNotBlockOthers(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	capped := f.fx.Project(t, "capped", testutil.Cols{"wip_limit": 1})
	other := f.fx.Project(t, "other")
	f.owned(t, "busy in capped", testutil.Cols{"status": "in_progress", "project_id": capped})
	f.task(t, f.owned(t, "held in capped", testutil.Cols{"status": "todo", "project_id": capped}), "queued", 3)
	free := f.task(t, f.owned(t, "other", testutil.Cols{"status": "todo", "project_id": other}), "queued", 1)
	if got := f.claim(t); got != free {
		t.Fatalf("claimed %q, want %s: a held run in a full project must not order others", got, free)
	}
}

// A run of an unstarted issue that blocks one of the owner's started issues is
// admitted past the cap regardless of urgency, and audited as
// unblocks_owner_wip. A run that blocks work nobody started is held.
func TestWIPCapUnblockingRunBypassIsAudited(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	prereq := f.issue(t, "prerequisite", "todo")
	started := f.issue(t, "started work", "in_progress")
	f.fx.Exec(t, `INSERT INTO issue_blocker (workspace_id, issue_id, blocker_issue_id, created_by_type, created_by_id)
		VALUES ($1, $2, $3, 'member', $1)`, f.fx.WorkspaceID, started, prereq)
	prereqTask := f.task(t, prereq, "queued", 2)
	f.task(t, f.issue(t, "unrelated", "todo"), "queued", 2)

	if got := f.claim(t); got != prereqTask {
		t.Fatalf("claimed %q, want the prerequisite run %s admitted past the cap", got, prereqTask)
	}
	if n := f.activityCount(t, prereq, "wip_cap_bypass"); n != 1 {
		t.Fatalf("wip_cap_bypass audit rows = %d, want 1", n)
	}
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q past the cap", got)
	}
}

func TestWIPCapBlockerOfNobodysWorkIsHeld(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	prereq := f.issue(t, "prerequisite", "todo")
	waiting := f.issue(t, "waiting work", "todo")
	f.fx.Exec(t, `INSERT INTO issue_blocker (workspace_id, issue_id, blocker_issue_id, created_by_type, created_by_id)
		VALUES ($1, $2, $3, 'member', $1)`, f.fx.WorkspaceID, waiting, prereq)
	prereqTask := f.task(t, prereq, "queued", 2)
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q: a blocker of unstarted work must not pass the cap (task %s)", got, prereqTask)
	}
}

// Open human decisions younger than 72 h do not count; older ones and blocked
// issues do.
func TestWIPCapDecisionAndBlockedCounting(t *testing.T) {
	setup := func(t *testing.T, age string) (*wipFixture, string) {
		f := newWIPFixture(t, wipCap1)
		waiting := f.issue(t, "waiting on a human", "blocked")
		f.fx.Exec(t, `INSERT INTO decision_request (id, workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, ask, escalation_class, origin, status, created_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, gen_random_uuid(), 'ask', 'reversible', 'asked', 'open', now() - $5::interval)`,
			f.fx.WorkspaceID, waiting, util.UUIDToString(f.agentID), f.fx.UserID, age)
		queued := f.task(t, f.issue(t, "fresh", "todo"), "queued", 2)
		return f, queued
	}
	t.Run("a fresh open decision does not count", func(t *testing.T) {
		f, queued := setup(t, "1 hour")
		if got := f.claim(t); got != queued {
			t.Fatalf("claimed %q, want %s", got, queued)
		}
	})
	t.Run("a decision open for 72 h counts again", func(t *testing.T) {
		f, queued := setup(t, "73 hours")
		if got := f.claim(t); got != "" {
			t.Fatalf("claimed %q, want hold (task %s)", got, queued)
		}
	})
	t.Run("blocked counts", func(t *testing.T) {
		f := newWIPFixture(t, wipCap1)
		f.issue(t, "stuck", "blocked")
		queued := f.task(t, f.issue(t, "fresh", "todo"), "queued", 2)
		if got := f.claim(t); got != "" {
			t.Fatalf("claimed %q, want hold (task %s)", got, queued)
		}
	})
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

type claimResult struct {
	id  string
	err error
}

// claimAsync claims for runtime on its own goroutine and reports the result on
// a channel, so a failure is raised on the test goroutine, never from a worker.
func (f *wipFixture) claimAsync(runtime pgtype.UUID) <-chan claimResult {
	out := make(chan claimResult, 1)
	go func() {
		got, err := f.svc.ClaimTaskForRuntime(context.Background(), runtime)
		r := claimResult{err: err}
		if got != nil {
			r.id = util.UUIDToString(got.ID)
		}
		out <- r
	}()
	return out
}

func wipWait(t *testing.T, ch <-chan claimResult, what string) claimResult {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("%s: %v", what, r.err)
		}
		return r
	case <-time.After(15 * time.Second):
		t.Fatalf("%s: claim did not finish", what)
		return claimResult{}
	}
}

// A project ceiling spans owners. Two owners on different runtimes claim into a
// project limited to one at the same moment: the project admission lock makes
// the count and the dispatch one step, so exactly one run is admitted.
func TestWIPCapProjectCeilingAdmitsOneOfTwoOwners(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := newWIPFixture(t, `{}`)
		project := f.fx.Project(t, "ceiling", testutil.Cols{"wip_limit": 1})
		runtimeB := f.fx.Runtime(t, "wip-runtime-b", testutil.Cols{"visibility": "public"})
		agentB := f.fx.Agent(t, "wip-agent-b", runtimeB)
		f.task(t, f.owned(t, "of A", testutil.Cols{"status": "todo", "project_id": project}), "queued", 2)
		f.taskOn(t, agentB, runtimeB, f.fx.Issue(t, "of B", testutil.Cols{
			"status": "todo", "project_id": project, "assignee_type": "agent", "assignee_id": agentB,
		}), 2)

		a, b := f.claimAsync(f.runtimeID), f.claimAsync(util.MustParseUUID(runtimeB))
		admitted := 0
		for _, ch := range []<-chan claimResult{a, b} {
			if wipWait(t, ch, "project race").id != "" {
				admitted++
			}
		}
		if admitted != 1 {
			t.Fatalf("round %d: %d runs admitted into a project limited to one, want 1", round, admitted)
		}
	}
}

// A capped project's admission lock is tried only by a claim with a queued
// start in that project, and never waited for. While another claim holds it,
// the claim of an unrelated project's start and of a started review complete
// at once, and the start into the capped project stays queued until the lock
// is released.
func TestWIPCapProjectLockOnlyHoldsStartsIntoThatProject(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	capped := f.fx.Project(t, "capped", testutil.Cols{"wip_limit": 5})
	other := f.fx.Project(t, "other")
	review := f.task(t, f.owned(t, "in review", testutil.Cols{"status": "in_review", "project_id": other}), "queued", 3)
	unrelated := f.task(t, f.owned(t, "start elsewhere", testutil.Cols{"status": "todo", "project_id": other}), "queued", 2)
	into := f.task(t, f.owned(t, "start into capped", testutil.Cols{"status": "todo", "project_id": capped}), "queued", 1)

	ctx := context.Background()
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = holder.Rollback(ctx)
		}
	}
	defer release()
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('wip-project:' || $1::text, 0))`, capped); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{review, unrelated} {
		if got := wipWait(t, f.claimAsync(f.runtimeID), "claim outside the locked project").id; got != want {
			t.Fatalf("claimed %q while the capped project was locked, want %s", got, want)
		}
	}
	if got := wipWait(t, f.claimAsync(f.runtimeID), "claim into the locked project").id; got != "" {
		t.Fatalf("a start into the locked project was claimed (%q) before the lock was released", got)
	}
	release()
	if got := wipWait(t, f.claimAsync(f.runtimeID), "claim after release").id; got != into {
		t.Fatalf("claimed %q after the lock was released, want %s", got, into)
	}
}

// holdWIPProjectLock holds a capped project's admission lock from another
// transaction until the test ends, as a concurrent claim would.
func (f *wipFixture) holdWIPProjectLock(t *testing.T, project string) {
	t.Helper()
	ctx := context.Background()
	holder, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Rollback(ctx) })
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('wip-project:' || $1::text, 0))`, project); err != nil {
		t.Fatal(err)
	}
}

// Bypasses stay nonblocking: with another claim holding the project's lock the
// urgent run and the run that unblocks the owner's started work are still
// admitted, and each is audited exactly once when the project is full and not
// at all when it has a spare slot.
func TestWIPCapBypassIsAuditedWhileTheProjectLockIsHeld(t *testing.T) {
	type bypass struct {
		name   string
		reason string
		setup  func(t *testing.T, f *wipFixture, project string) (issue string, task string)
	}
	bypasses := []bypass{
		{"urgent", "urgent", func(t *testing.T, f *wipFixture, project string) (string, string) {
			issue := f.owned(t, "urgent start", testutil.Cols{"status": "todo", "project_id": project})
			return issue, f.task(t, issue, "queued", 4)
		}},
		{"unblocks owner work", "unblocks_owner_wip", func(t *testing.T, f *wipFixture, project string) (string, string) {
			prereq := f.owned(t, "prerequisite", testutil.Cols{"status": "todo", "project_id": project})
			started := f.owned(t, "started work", testutil.Cols{"status": "in_progress"})
			f.fx.Exec(t, `INSERT INTO issue_blocker (workspace_id, issue_id, blocker_issue_id, created_by_type, created_by_id)
				VALUES ($1, $2, $3, 'member', $1)`, f.fx.WorkspaceID, started, prereq)
			return prereq, f.task(t, prereq, "queued", 2)
		}},
	}
	for _, b := range bypasses {
		for _, full := range []bool{true, false} {
			// Limit 1 in both states: the spare case dispatches into the last
			// free slot, which is not a bypass; the full case exceeds the cap.
			name := b.name + "/last free slot"
			const limit = 1
			if full {
				name = b.name + "/full project"
			}
			t.Run(name, func(t *testing.T) {
				f := newWIPFixture(t, `{}`)
				project := f.fx.Project(t, "capped", testutil.Cols{"wip_limit": limit})
				if full {
					f.owned(t, "fills the project", testutil.Cols{"status": "in_progress", "project_id": project})
				}
				issue, task := b.setup(t, f, project)
				f.holdWIPProjectLock(t, project)

				if got := wipWait(t, f.claimAsync(f.runtimeID), "bypass claim").id; got != task {
					t.Fatalf("claimed %q with the project lock held, want the bypass run %s", got, task)
				}
				want := 0
				if full {
					want = 1
				}
				if n := f.activityCount(t, issue, "wip_cap_bypass"); n != want {
					t.Fatalf("wip_cap_bypass rows = %d, want %d", n, want)
				}
				if full {
					var details map[string]any
					var raw []byte
					if err := f.pool.QueryRow(context.Background(), `SELECT details FROM activity_log WHERE issue_id = $1 AND action = 'wip_cap_bypass'`, issue).Scan(&raw); err != nil {
						t.Fatal(err)
					}
					_ = json.Unmarshal(raw, &details)
					if details["reason"] != b.reason {
						t.Fatalf("bypass reason = %v, want %s", details["reason"], b.reason)
					}
				}
			})
		}
	}
}
