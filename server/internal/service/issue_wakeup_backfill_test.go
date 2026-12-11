package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// backfillRun inserts the run that registers the rule: running on issue,
// started ten minutes ago.
func backfillRun(t *testing.T, f principalFixture, issue pgtype.UUID, agent string) string {
	t.Helper()
	return f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "running", "started_at": testutil.Raw("now()-interval '10 minutes'"),
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")})
}

func backfillCreate(t *testing.T, f principalFixture, s *IssueWakeupService, issue pgtype.UUID, source string, in WakeupInput) db.IssueWakeup {
	t.Helper()
	src := pgtype.UUID{}
	if source != "" {
		src = parseTestUUID(t, source)
	}
	w, err := s.Create(context.Background(), issue, parseTestUUID(t, f.UserID), src, in)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func pendingReceipts(t *testing.T, f principalFixture, w db.IssueWakeup) int {
	t.Helper()
	return f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND processed_at IS NULL", w.ID)
}

var commentRule = WakeupInput{Kind: "event", EventTypes: []string{"comment.created"}, Instruction: "react"}

func TestWakeupBackfillEligibleCommentAfterRunStart(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	comment := f.Comment(t, util.UUIDToString(issue), "arrived after the run started")
	in := commentRule
	in.AgentID = agent
	w := backfillCreate(t, f, s, issue, source, in)
	if n := pendingReceipts(t, f, w); n != 1 {
		t.Fatalf("pending receipts = %d, want the already-recorded comment", n)
	}
	if n := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND event_type='comment.created' AND payload->>'comment_id'=$2 AND payload->>'backfilled'='true'", w.ID, comment); n != 1 {
		t.Fatal("the receipt does not name the backfilled comment")
	}
	got, err := f.q.GetIssueWakeup(context.Background(), db.GetIssueWakeupParams{ID: w.ID, WorkspaceID: w.WorkspaceID})
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled {
		t.Fatal("a once rule with a captured input must not capture a second one")
	}
}

func TestWakeupBackfillContinuousRuleStaysEnabled(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	f.Comment(t, util.UUIDToString(issue), "arrived after the run started")
	in := commentRule
	in.AgentID, in.Mode = agent, "continuous"
	w := backfillCreate(t, f, s, issue, source, in)
	got, err := f.q.GetIssueWakeup(context.Background(), db.GetIssueWakeupParams{ID: w.ID, WorkspaceID: w.WorkspaceID})
	if err != nil || !got.Enabled || pendingReceipts(t, f, w) != 1 {
		t.Fatalf("continuous rule: enabled=%t pending=%d err=%v", got.Enabled, pendingReceipts(t, f, w), err)
	}
}

func TestWakeupBackfillRejectsEventFromBeforeTheRun(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	f.Comment(t, util.UUIDToString(issue), "stale", testutil.Cols{"created_at": testutil.Raw("now()-interval '1 hour'")})
	in := commentRule
	in.AgentID = agent
	if n := pendingReceipts(t, f, backfillCreate(t, f, s, issue, source, in)); n != 0 {
		t.Fatalf("a pre-start comment produced %d receipts", n)
	}
}

func TestWakeupBackfillNoMatchingEvent(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	in := commentRule
	in.AgentID = agent
	w := backfillCreate(t, f, s, issue, source, in)
	got, err := f.q.GetIssueWakeup(context.Background(), db.GetIssueWakeupParams{ID: w.ID, WorkspaceID: w.WorkspaceID})
	if err != nil || pendingReceipts(t, f, w) != 0 || !got.Enabled {
		t.Fatalf("no event: pending=%d enabled=%t err=%v", pendingReceipts(t, f, w), got.Enabled, err)
	}
	// The rule is still live for the next real event.
	f.Comment(t, util.UUIDToString(issue), "later")
	if n := pendingReceipts(t, f, w); n != 1 {
		t.Fatalf("a later comment captured %d receipts", n)
	}
}

func TestWakeupBackfillIgnoresOtherEventTypes(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	f.Comment(t, util.UUIDToString(issue), "after start")
	w := backfillCreate(t, f, s, issue, source, WakeupInput{AgentID: agent, Kind: "event", EventTypes: []string{"task.failed"}, Instruction: "react"})
	if n := pendingReceipts(t, f, w); n != 0 {
		t.Fatalf("a comment satisfied a task.failed rule: %d receipts", n)
	}
}

func TestWakeupBackfillSkipsTheCreatingRunsOwnComment(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	f.Comment(t, util.UUIDToString(issue), "mine", testutil.Cols{"author_type": "agent", "author_id": agent, "source_task_id": source})
	in := commentRule
	in.AgentID = agent
	if n := pendingReceipts(t, f, backfillCreate(t, f, s, issue, source, in)); n != 0 {
		t.Fatalf("the run's own comment woke its rule: %d", n)
	}
}

func TestWakeupBackfillNeedsARunOnThisIssue(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	f.Comment(t, util.UUIDToString(issue), "after start")
	in := commentRule
	in.AgentID = agent
	// A person registers with no creating run: there is no start to bound by.
	if n := pendingReceipts(t, f, backfillCreate(t, f, s, issue, "", in)); n != 0 {
		t.Fatalf("a member registration backfilled %d receipts", n)
	}
	// A run of another issue cannot widen this issue's window.
	other := f.Issue(t, "Other issue")
	f.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", other)
	foreign := backfillRun(t, f, parseTestUUID(t, other), agent)
	if n := pendingReceipts(t, f, backfillCreate(t, f, s, issue, foreign, in)); n != 0 {
		t.Fatalf("a foreign run backfilled %d receipts", n)
	}
	// A run that has not started has no start to bound by either.
	unstarted := f.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")})
	if n := pendingReceipts(t, f, backfillCreate(t, f, s, issue, unstarted, in)); n != 0 {
		t.Fatalf("an unstarted run backfilled %d receipts", n)
	}
}

func TestWakeupBackfillTerminalRunsAfterStart(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	runtime := testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")
	fresh := f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "completed", "runtime_id": runtime, "completed_at": testutil.Raw("now()")})
	f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "completed", "runtime_id": runtime, "completed_at": testutil.Raw("now()-interval '1 hour'")})
	w := backfillCreate(t, f, s, issue, source, WakeupInput{AgentID: agent, Kind: "event", EventTypes: []string{"task.completed"}, Instruction: "inspect"})
	if n := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND payload->>'task_id'=$2", w.ID, fresh); n != 1 {
		t.Fatalf("the run finished after the start produced %d receipts", n)
	}
	if n := pendingReceipts(t, f, w); n != 1 {
		t.Fatalf("pending receipts = %d, want only the post-start run (the pre-start run is stale)", n)
	}
}

// More rejected candidates than the replay bound must not hide the eligible one.
func TestWakeupBackfillEligibleCommentBehindManyRejectedOnes(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	for range wakeupBackfillLimit + 5 {
		f.Comment(t, util.UUIDToString(issue), "mine", testutil.Cols{"author_type": "agent", "author_id": agent, "source_task_id": source})
	}
	eligible := f.Comment(t, util.UUIDToString(issue), "from a person")
	in := commentRule
	in.AgentID = agent
	w := backfillCreate(t, f, s, issue, source, in)
	if n := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND payload->>'comment_id'=$2", w.ID, eligible); n != 1 {
		t.Fatalf("the eligible comment behind %d own-run comments was not replayed (%d)", wakeupBackfillLimit+5, n)
	}
}

func TestWakeupBackfillFilteredCommentActorBehindManyOthers(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	other := f.member(t, "backfill other")
	for range wakeupBackfillLimit + 5 {
		f.Comment(t, util.UUIDToString(issue), "noise", testutil.Cols{"author_id": other})
	}
	wanted := f.Comment(t, util.UUIDToString(issue), "from the filtered actor")
	in := commentRule
	in.AgentID, in.FilterActorType, in.FilterActorID = agent, "member", f.UserID
	w := backfillCreate(t, f, s, issue, source, in)
	if n := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND payload->>'comment_id'=$2", w.ID, wanted); n != 1 {
		t.Fatalf("the filtered actor's comment behind other comments was not replayed (%d)", n)
	}
}

func TestWakeupBackfillAgentFilteredRunBehindManyOthers(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	source := backfillRun(t, f, issue, agent)
	runtime := testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")
	noise := f.privateAgentOwnedBy(t, f.UserID, "backfill noise")
	for range wakeupBackfillLimit + 5 {
		f.Task(t, noise, testutil.Cols{"issue_id": issue, "status": "completed", "runtime_id": runtime, "completed_at": testutil.Raw("now()")})
	}
	wanted := f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "completed", "runtime_id": runtime, "completed_at": testutil.Raw("now()")})
	w := backfillCreate(t, f, s, issue, source, WakeupInput{AgentID: agent, Kind: "event", EventTypes: []string{"task.completed"}, FilterAgentID: agent, Instruction: "inspect"})
	if n := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND payload->>'task_id'=$2", w.ID, wanted); n != 1 {
		t.Fatalf("the filtered agent's run behind %d other runs was not replayed (%d)", wakeupBackfillLimit+5, n)
	}
}
