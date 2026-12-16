package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-10352: one tag per ask. A run that already pinged a member, or opened a
// card for them, gets no second ping from recovery, and an agent comment cannot
// tag a member whose first ping is still unanswered.

func dedupeFixture(t *testing.T) askGuardCommentFixture {
	t.Helper()
	setAskGuardMode(t, "block")
	f := newAskGuardCommentFixture(t)
	dbfx.Cleanup(t, `DELETE FROM ask_recovery_notice WHERE issue_id = $1`, f.issueID)
	return f
}

// Case 1: a refused @member comment, then the same run's accepted --notify-only
// comment that tags the member: the FYI is the ping, recovery sends nothing.
func TestAskRecoverySkipsMemberTheRunAlreadyTaggedInNotifyOnly(t *testing.T) {
	f := dedupeFixture(t)
	text := "Please decide whether to waive or rewrite it: " + f.mention()
	f.post(t, map[string]any{"content": text}).Want(http.StatusUnprocessableEntity)
	event := openBlockEventID(t, f)
	f.post(t, map[string]any{"content": text, "notify_only": true}).Want(http.StatusCreated)
	f.endRun(t)

	deliverRecoveries(t)
	deliverRecoveries(t)

	if n := recoveryNotices(t, event); n != 0 {
		t.Fatalf("recovery notices = %d, want 0", n)
	}
	if got := noticeMessages(t, f.humanID); got != 0 {
		t.Fatalf("DM messages = %d, want 0", got)
	}
	if got := noticeInbox(t, f.humanID, f.issueID); got != 0 {
		t.Fatalf("recovery inbox items = %d, want 0", got)
	}
}

// The --notify-only post also closes the refused event of the member it tags.
func TestNotifyOnlyPostClearsEventOfTheMemberItTags(t *testing.T) {
	f := dedupeFixture(t)
	text := "Please decide whether to waive or rewrite it: " + f.mention()
	f.post(t, map[string]any{"content": text}).Want(http.StatusUnprocessableEntity)
	event := openBlockEventID(t, f)
	posted := f.post(t, map[string]any{"content": text, "notify_only": true}).Want(http.StatusCreated)
	cleared, by := eventClearedByComment(t, event)
	if !cleared || by != commentID(t, posted) {
		t.Fatalf("event cleared=%v by %q, want cleared by the --notify-only comment", cleared, by)
	}
}

// Case 2: a refused memberless comment, then a decision request to the default
// recipient from the same run: the card is the ping.
func TestAskRecoverySkipsDefaultRecipientTheRunAlreadyAsked(t *testing.T) {
	setAskGuardMode(t, "block")
	fixture := newSingleCallFixture(t)
	dbfx.Exec(t, `UPDATE issue SET requested_by_id = $1 WHERE id = $2`, fixture.humanID, fixture.issueID)
	testutil.Call(t, testHandler.RequestDecision, fixture.call(fixture.body())).Want(http.StatusCreated)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, fixture.taskID)
	event := insertRepairEvent(t, fixture.intentFixture, fixture.taskID, "comment_ask", nil, "Please decide this.")
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM ask_recovery_notice WHERE event_id = $1`, event) })

	deliverRecoveries(t)

	if n := recoveryNotices(t, event); n != 0 {
		t.Fatalf("recovery notices = %d, want 0", n)
	}
	if !eventCleared(t, event) {
		t.Fatal("the event stays open")
	}
}

// Case 3: a --waiting-on move after the run tagged the member in a comment sends
// no wait_notice; a move that hands the issue to an agent step records none.
func TestWaitingMoveSendsNoNoticeAfterTheRunTaggedTheMember(t *testing.T) {
	setWaitingOnMode(t, "warn")
	f := typedAskFixture(t)
	f.setStatus(t, "in_progress")
	f.post(t, map[string]any{"content": "FYI for " + f.mention(), "notify_only": true}).Want(http.StatusCreated)
	f.move(t, "in_review", map[string]any{"waiting_on": "member:" + f.humanID}).Want(http.StatusOK)
	f.endRun(t)
	deliverRecoveries(t)

	if n := f.notices(t); n != 0 {
		t.Fatalf("notices = %d, want 0", n)
	}
	if got := noticeMessages(t, f.humanID); got != 0 {
		t.Fatalf("DM messages = %d, want 0", got)
	}
}

func TestWaitingMoveToAgentStepRecordsNoNotice(t *testing.T) {
	setWaitingOnMode(t, "warn")
	f := typedAskFixture(t)
	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+f.issueID, nil), "id", f.issueID)
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", f.agentID)
	req.Header.Set("X-Task-ID", f.taskID)
	waitingOn := "member:" + f.humanID
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(f.issueID))
	if err != nil {
		t.Fatal(err)
	}
	if testHandler.typedWaitingMoveNotice(req, issue, &waitingOn, true) != nil {
		t.Fatal("a move into an agent step must record no notice")
	}
	if testHandler.typedWaitingMoveNotice(req, issue, &waitingOn, false) == nil {
		t.Fatal("a move into a person's step must record the notice")
	}
}

// Case 4a: a second ask while the first notice is unanswered is closed, not sent.
func TestAskRecoverySecondAskRidesTheOpenNotice(t *testing.T) {
	f := dedupeFixture(t)
	first := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "First question for the member.")
	f.endRun(t)
	deliverRecoveries(t)
	second := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "Second question for the member.")
	deliverRecoveries(t)

	if n := recoveryNotices(t, first); n != 1 {
		t.Fatalf("notices for the first ask = %d, want 1", n)
	}
	if n := recoveryNotices(t, second); n != 0 {
		t.Fatalf("notices for the second ask = %d, want 0", n)
	}
	if !eventCleared(t, second) {
		t.Fatal("the second event stays open")
	}
}

// Case 4b: once the member answers, a new ask is sent again.
func TestAskRecoveryNewAskAfterTheMemberAnswers(t *testing.T) {
	f := dedupeFixture(t)
	first := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "First question for the member.")
	f.endRun(t)
	deliverRecoveries(t)
	dbfx.Exec(t, `UPDATE ask_recovery_notice SET delivered_at = delivered_at - interval '1 minute' WHERE event_id = $1`, first)
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "member", "author_id": f.humanID, "content": "Answered."})
	second := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "Second question for the member.")
	deliverRecoveries(t)

	if n := recoveryNotices(t, second); n != 1 {
		t.Fatalf("notices for the ask after the answer = %d, want 1", n)
	}
}

// Case 4c: an agent comment cannot tag a member whose first ping is unanswered.
func TestAgentCommentCannotTagMemberTwiceBeforeAnswer(t *testing.T) {
	f := dedupeFixture(t)
	f.post(t, map[string]any{"content": "First FYI " + f.mention(), "notify_only": true}).Want(http.StatusCreated)
	res := f.post(t, map[string]any{"content": "Second FYI " + f.mention(), "notify_only": true}).Want(http.StatusUnprocessableEntity)
	if want := "existing thread"; !strings.Contains(res.Text(), want) {
		t.Fatalf("422 body lacks %q: %s", want, res.Text())
	}
	if n := f.comments(t); n != 1 {
		t.Fatalf("comments = %d, want 1", n)
	}
	if n := f.events(t, "block"); n != 0 {
		t.Fatalf("the refused repeat tag opened %d block events, want 0", n)
	}
	// A comment that tags no one, or the member after they answered, is fine.
	f.post(t, map[string]any{"content": "No tag here.", "notify_only": true}).Want(http.StatusCreated)
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "member", "author_id": f.humanID, "content": "Answered."})
	f.post(t, map[string]any{"content": "Third FYI " + f.mention(), "notify_only": true}).Want(http.StatusCreated)
}

// Item 4: a notice joins the thread the ask is in instead of opening a root.
func TestAskRecoveryNoticeJoinsTheThreadOfTheRun(t *testing.T) {
	f := dedupeFixture(t)
	root := dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "member", "author_id": f.humanID, "content": "Root thread."})
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "agent", "author_id": f.agentID, "source_task_id": f.taskID, "parent_id": root, "content": "Reply in the thread."})
	event := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "A question for the member.")
	f.endRun(t)
	// The member's own root comment is not a ping and does not answer a later one.
	dbfx.Exec(t, `UPDATE comment SET created_at = created_at - interval '1 hour' WHERE id = $1`, root)
	deliverRecoveries(t)

	var parent *string
	dbfx.QueryRow(t, `SELECT c.parent_id::text FROM ask_recovery_notice n JOIN comment c ON c.id = n.comment_id WHERE n.event_id = $1`, event).Scan(&parent)
	if parent == nil || *parent != root {
		t.Fatalf("notice parent = %v, want the thread root %s", parent, root)
	}
}

// A run that only wrote top-level comments keeps the notice a new thread.
func TestAskRecoveryNoticeStaysTopLevelWithoutAThread(t *testing.T) {
	f := dedupeFixture(t)
	event := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "A question for the member.")
	f.endRun(t)
	deliverRecoveries(t)
	var parent *string
	dbfx.QueryRow(t, `SELECT c.parent_id::text FROM ask_recovery_notice n JOIN comment c ON c.id = n.comment_id WHERE n.event_id = $1`, event).Scan(&parent)
	if parent != nil {
		t.Fatalf("notice parent = %s, want none", *parent)
	}
}
