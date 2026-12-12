package service

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12167: the WIP cap gates every way an issue starts or restarts work, not
// only the todo path (CHE-5976: 44 of 50 entries bypassed a todo-only cap via
// need_decision, blocked, agent_review and direct starts).

var wipEntryStatuses = []string{"todo", "blocked", "need_decision", "agent_review"}

func TestWIPCapHoldsEveryEntryPathAtCap(t *testing.T) {
	for _, status := range wipEntryStatuses {
		t.Run(status, func(t *testing.T) {
			f := newWIPFixture(t, wipCap1)
			f.issue(t, "busy", "in_progress")
			held := f.task(t, f.issue(t, "entry", status), "queued", 2)
			if got := f.claim(t); got != "" {
				t.Fatalf("claimed %q at the cap, want the %s run held", got, status)
			}
			m := f.holdMarker(t, held)
			if m == nil || m["reason"] != "wip_cap" || m["limit"] != float64(1) || m["in_flight"] != float64(1) {
				t.Fatalf("wip_hold = %v, want reason wip_cap limit 1 in_flight 1", m)
			}
		})
	}
}

func TestWIPCapHoldsDirectStartAtCap(t *testing.T) {
	// An issue written straight to in_progress with its first run queued never
	// went through a gated status. It is held like any other entry.
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	held := f.task(t, f.issue(t, "direct start", "in_progress"), "queued", 2)
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q at the cap, want the direct start held", got)
	}
	if f.holdMarker(t, held) == nil {
		t.Fatal("held direct start has no wip_hold marker")
	}
}

func TestWIPCapDirectStartDoesNotCountItself(t *testing.T) {
	// cap 2, one busy issue: the direct start fits and must not fill the slot
	// it is asking for.
	f := newWIPFixture(t, `{"wip_cap": {"limit": 2}}`)
	f.issue(t, "busy", "in_progress")
	start := f.task(t, f.issue(t, "direct start", "in_progress"), "queued", 2)
	if got := f.claim(t); got != start {
		t.Fatalf("claimed %q, want the direct start %s admitted into the free slot", got, start)
	}
}

func TestWIPCapContinuationOfStartedIssueIsNotHeld(t *testing.T) {
	// An in_progress issue that already had a run is finishing work, not
	// entering it. It holds its slot already and is never held.
	f := newWIPFixture(t, wipCap1)
	issue := f.issue(t, "started", "in_progress")
	f.task(t, issue, "completed", 2)
	f.fx.Exec(t, `UPDATE agent_task_queue SET first_dispatched_at = now() - interval '5 minutes' WHERE issue_id = $1`, issue)
	next := f.task(t, issue, "queued", 2)
	if got := f.claim(t); got != next {
		t.Fatalf("claimed %q, want the continuation %s admitted at the cap", got, next)
	}
}

func TestWIPCapAdmittedEntryRunsHoldASlot(t *testing.T) {
	for _, status := range wipEntryStatuses {
		t.Run(status, func(t *testing.T) {
			f := newWIPFixture(t, wipCap1)
			first := f.task(t, f.issue(t, "first", status), "queued", 3)
			second := f.task(t, f.issue(t, "second", status), "queued", 2)
			if got := f.claim(t); got != first {
				t.Fatalf("claimed %q, want first %s", got, first)
			}
			if got := f.claim(t); got != "" {
				t.Fatalf("claimed %q past the cap (second %s)", got, second)
			}
		})
	}
}

func TestWIPCapUrgentBypassOnEveryEntryPath(t *testing.T) {
	for _, status := range append([]string{"in_progress"}, wipEntryStatuses...) {
		t.Run(status, func(t *testing.T) {
			f := newWIPFixture(t, wipCap1)
			f.issue(t, "busy", "in_progress")
			issue := f.issue(t, "urgent", status)
			urgent := f.task(t, issue, "queued", 4)
			if got := f.claim(t); got != urgent {
				t.Fatalf("claimed %q, want the urgent run %s admitted past the cap", got, urgent)
			}
			if n := f.activityCount(t, issue, "wip_cap_bypass"); n != 1 {
				t.Fatalf("wip_cap_bypass audit rows = %d, want 1", n)
			}
		})
	}
}

func TestWIPCapUrgentBypassOffHoldsUrgentEntry(t *testing.T) {
	f := newWIPFixture(t, `{"wip_cap": {"limit": 1, "urgent_bypass": false}}`)
	f.issue(t, "busy", "in_progress")
	f.task(t, f.issue(t, "urgent", "blocked"), "queued", 4)
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q, want the urgent run held with urgent_bypass off", got)
	}
}

func TestWIPCapUnblockingRunBypassOnOtherEntryPath(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	prereq := f.issue(t, "prerequisite", "blocked")
	waiting := f.issue(t, "waiting work", "todo")
	f.fx.Exec(t, `INSERT INTO issue_blocker (workspace_id, issue_id, blocker_issue_id, created_by_type, created_by_id)
		VALUES ($1, $2, $3, 'member', $1)`, f.fx.WorkspaceID, waiting, prereq)
	prereqTask := f.task(t, prereq, "queued", 2)
	f.task(t, waiting, "queued", 2)
	if got := f.claim(t); got != prereqTask {
		t.Fatalf("claimed %q, want the prerequisite run %s", got, prereqTask)
	}
	if n := f.activityCount(t, prereq, "wip_cap_bypass"); n != 1 {
		t.Fatalf("wip_cap_bypass audit rows = %d, want 1", n)
	}
}

func TestWIPCapRunsWithoutIssueAreNeverHeld(t *testing.T) {
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	chat := f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "status": "queued", "priority": 2,
	})
	if got := f.claim(t); got != chat {
		t.Fatalf("claimed %q, want the issue-less run %s", got, chat)
	}
}

func TestWIPCapAutoReleaseHeldEntryRun(t *testing.T) {
	for _, status := range []string{"blocked", "need_decision", "agent_review", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			f := newWIPFixture(t, wipCap1)
			busy := f.issue(t, "busy", "in_progress")
			held := f.task(t, f.issue(t, "held", status), "queued", 2)
			if got := f.claim(t); got != "" {
				t.Fatalf("claimed %q at the cap", got)
			}
			f.fx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, busy)
			released, err := f.svc.ReleaseWIPHeld(context.Background(), util.MustParseUUID(f.fx.WorkspaceID))
			if err != nil {
				t.Fatal(err)
			}
			if len(released) != 1 || util.UUIDToString(released[0].ID) != held {
				t.Fatalf("released %v, want %s", released, held)
			}
			if got := f.claim(t); got != held {
				t.Fatalf("claimed %q after release, want %s", got, held)
			}
		})
	}
}

// moveEntry records that the issue entered its current status `ago` minutes
// ago, the way the status write does (an activity_log status_changed row).
func (f *wipFixture) moveEntry(t *testing.T, issueID, to string, ago int) {
	t.Helper()
	f.fx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, action, details, created_at)
		VALUES ($1, $2, 'status_changed', jsonb_build_object('to', $3::text), now() - make_interval(mins => $4))`,
		f.fx.WorkspaceID, issueID, to, ago)
}

func (f *wipFixture) finishedRun(t *testing.T, issueID string, dispatchedAgo, completedAgo int) {
	t.Helper()
	id := f.task(t, issueID, "completed", 2)
	f.fx.Exec(t, `UPDATE agent_task_queue SET first_dispatched_at = now() - make_interval(mins => $2),
		completed_at = now() - make_interval(mins => $3) WHERE id = $1`, id, dispatchedAgo, completedAgo)
}

func TestWIPCapHoldsDirectStartAfterEarlierRunsAtFullCap(t *testing.T) {
	// CHE-12167 review: an issue that ran long ago, was blocked (its run
	// finished, so it holds no slot) and was then moved straight to
	// in_progress is a new entry. Its old dispatch must not count as a slot.
	f := newWIPFixture(t, wipCap1)
	f.issue(t, "busy", "in_progress")
	issue := f.issue(t, "restarted", "in_progress")
	f.finishedRun(t, issue, 60, 55)
	f.moveEntry(t, issue, "blocked", 50)
	f.moveEntry(t, issue, "in_progress", 5)
	held := f.task(t, issue, "queued", 2)
	if got := f.claim(t); got != "" {
		t.Fatalf("claimed %q at the cap, want the restart held", got)
	}
	if f.holdMarker(t, held) == nil {
		t.Fatal("held restart has no wip_hold marker")
	}
}

func TestWIPCapContinuationAfterAdmittedEntryIsNotHeld(t *testing.T) {
	// A todo run admitted into a slot, then the issue moved to in_progress
	// while that run was still active: the slot carries over, so the next run
	// continues work and is never held.
	f := newWIPFixture(t, wipCap1)
	issue := f.issue(t, "started", "in_progress")
	f.finishedRun(t, issue, 20, 2)
	f.moveEntry(t, issue, "in_progress", 10)
	next := f.task(t, issue, "queued", 2)
	if got := f.claim(t); got != next {
		t.Fatalf("claimed %q, want the continuation %s", got, next)
	}
}

func TestWIPCapContinuationAfterEntryRunIsNotHeld(t *testing.T) {
	// The first run after the move to in_progress already holds the slot.
	f := newWIPFixture(t, wipCap1)
	issue := f.issue(t, "started", "in_progress")
	f.moveEntry(t, issue, "in_progress", 30)
	f.finishedRun(t, issue, 25, 20)
	next := f.task(t, issue, "queued", 2)
	if got := f.claim(t); got != next {
		t.Fatalf("claimed %q, want the continuation %s", got, next)
	}
}
