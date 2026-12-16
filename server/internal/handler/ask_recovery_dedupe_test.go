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

func (f askGuardCommentFixture) memberAnswers(t *testing.T) {
	t.Helper()
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "member", "author_id": f.humanID, "content": "Answered."})
}

// Case 1: a refused @member comment, then the same run's accepted --notify-only
// comment that tags the member: the FYI is the ping, recovery sends nothing,
// even when the member answered before recovery ran.
func TestAskRecoverySkipsMemberTheRunAlreadyTaggedInNotifyOnly(t *testing.T) {
	for _, answered := range []bool{false, true} {
		name := map[bool]string{false: "unanswered", true: "answered"}[answered]
		t.Run(name, func(t *testing.T) {
			f := dedupeFixture(t)
			text := "Please decide whether to waive or rewrite it: " + f.mention()
			f.post(t, map[string]any{"content": text}).Want(http.StatusUnprocessableEntity)
			event := openBlockEventID(t, f)
			f.post(t, map[string]any{"content": text, "notify_only": true}).Want(http.StatusCreated)
			if answered {
				f.memberAnswers(t)
			}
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
		})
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
// recipient from the same run, which the member answers before recovery runs:
// the card was the ping, so recovery sends nothing.
func TestAskRecoverySkipsDefaultRecipientTheRunAlreadyAsked(t *testing.T) {
	setAskGuardMode(t, "block")
	fixture := newSingleCallFixture(t)
	guard := askGuardCommentFixture{fixture.intentFixture}
	dbfx.Exec(t, `UPDATE issue SET requested_by_id = $1 WHERE id = $2`, fixture.humanID, fixture.issueID)
	guard.post(t, map[string]any{"content": notifyClearReport}).Want(http.StatusUnprocessableEntity)
	event := openBlockEventID(t, guard)
	if n := dbfx.Count(t, `SELECT count(*) FROM ask_guard_event WHERE id = $1 AND member_id IS NULL`, event); n != 1 {
		t.Fatal("the refused comment must leave a memberless event")
	}
	testutil.Call(t, testHandler.RequestDecision, fixture.call(fixture.body())).Want(http.StatusCreated)
	dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE issue_id = $1`, fixture.issueID)
	guard.memberAnswers(t)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, fixture.taskID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM ask_recovery_notice WHERE event_id = $1`, event)
	})

	deliverRecoveries(t)

	if n := recoveryNotices(t, event); n != 0 {
		t.Fatalf("recovery notices = %d, want 0", n)
	}
	if !eventCleared(t, event) {
		t.Fatal("the event stays open")
	}
}

// A named recipient is covered by the card the run opened for them, even once
// answered: a refused repeat tag of the same member later sends no notice.
func TestAskRecoverySkipsNamedMemberTheRunAlreadyAskedByCard(t *testing.T) {
	setAskGuardMode(t, "block")
	fixture := newSingleCallFixture(t)
	guard := askGuardCommentFixture{fixture.intentFixture}
	testutil.Call(t, testHandler.RequestDecision, fixture.call(fixture.body())).Want(http.StatusCreated)
	dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE issue_id = $1`, fixture.issueID)
	guard.memberAnswers(t)
	guard.post(t, map[string]any{"content": "Please decide whether to waive or rewrite it: " + guard.mention()}).Want(http.StatusUnprocessableEntity)
	event := openBlockEventID(t, guard)
	if n := dbfx.Count(t, `SELECT count(*) FROM ask_guard_event WHERE id = $1 AND member_id = $2`, event, fixture.humanID); n != 1 {
		t.Fatal("the refused comment must name the member")
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, fixture.taskID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM ask_recovery_notice WHERE event_id = $1`, event)
	})

	deliverRecoveries(t)

	if n := recoveryNotices(t, event); n != 0 {
		t.Fatalf("recovery notices = %d, want 0", n)
	}
}

// Case 3: a --waiting-on move after the run commented on the issue, tagged or
// not, sends no wait_notice.
func TestWaitingMoveSendsNoNoticeAfterTheRunCommented(t *testing.T) {
	for name, content := range map[string]string{"tagged": "FYI for MENTION", "untagged": "Status update with no tag."} {
		t.Run(name, func(t *testing.T) {
			setWaitingOnMode(t, "warn")
			f := typedAskFixture(t)
			f.setStatus(t, "in_progress")
			f.post(t, map[string]any{"content": strings.Replace(content, "MENTION", f.mention(), 1), "notify_only": true}).Want(http.StatusCreated)
			f.move(t, "in_review", map[string]any{"waiting_on": "member:" + f.humanID}).Want(http.StatusOK)
			f.endRun(t)
			deliverRecoveries(t)

			if n := f.notices(t); n != 0 {
				t.Fatalf("notices = %d, want 0", n)
			}
			if got := noticeMessages(t, f.humanID); got != 0 {
				t.Fatalf("DM messages = %d, want 0", got)
			}
		})
	}
}

// Case 3, workflow wiring: a move into a status whose column hands the issue to
// an agent records no wait_notice; the same move in a project with no handler
// records one.
func TestWaitingMoveToConfiguredAgentHandlerRecordsNoNotice(t *testing.T) {
	for _, handled := range []bool{true, false} {
		name := map[bool]string{true: "agent handler", false: "no handler"}[handled]
		t.Run(name, func(t *testing.T) {
			setWaitingOnMode(t, "warn")
			f := typedAskFixture(t)
			f.setStatus(t, "in_progress")
			projectID := createWorkflowTestProject(t, "Wait notice routing "+workflowTestSuffix())
			if handled {
				handler := reviewerAgent(t, "codex", "gpt-5.5")
				dbfx.Exec(t, `UPDATE agent SET permission_mode = 'public_to' WHERE id = $1`, handler)
				dbfx.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": handler, "target_type": "workspace", "target_id": testWorkspaceID})
				setColumnHandoff(t, projectID, "blocked", handToAgent(handler, "Resolve the blocker.")).Want(http.StatusOK)
			}
			dbfx.Exec(t, `UPDATE issue SET project_id = $1 WHERE id = $2`, projectID, f.issueID)
			f.move(t, "blocked", map[string]any{"waiting_on": "member:" + f.humanID}).Want(http.StatusOK)

			want := 1
			if handled {
				want = 0
			}
			if got := dbfx.Count(t, `SELECT count(*) FROM ask_guard_event WHERE issue_id = $1 AND operation_kind = 'wait_notice'`, f.issueID); got != want {
				t.Fatalf("wait_notice events = %d, want %d", got, want)
			}
		})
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
	f.memberAnswers(t)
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
	f.memberAnswers(t)
	f.post(t, map[string]any{"content": "Third FYI " + f.mention(), "notify_only": true}).Want(http.StatusCreated)
}

// A bare mention URI in text never notifies, so it is not a ping: the first real
// tag after it is allowed, and recovery still sends its notice.
func TestBareMentionURIIsNotAPing(t *testing.T) {
	f := dedupeFixture(t)
	f.post(t, map[string]any{"content": "See mention://member/" + f.humanID + " in the log."}).Want(http.StatusCreated)
	f.post(t, map[string]any{"content": "First real tag " + f.mention(), "notify_only": true}).Want(http.StatusCreated)

	g := dedupeFixture(t)
	g.post(t, map[string]any{"content": "See mention://member/" + g.humanID + " in the log."}).Want(http.StatusCreated)
	event := insertRepairEvent(t, g.intentFixture, g.taskID, "comment_ask", g.humanID, "A question for the member.")
	g.endRun(t)
	deliverRecoveries(t)
	if n := dbfx.Count(t, `SELECT count(*) FROM ask_recovery_notice WHERE event_id = $1 AND state = 'delivered'`, event); n != 1 {
		t.Fatalf("notices after a bare URI = %d, want 1", n)
	}
}

func noticeParent(t *testing.T, event string) *string {
	t.Helper()
	var parent *string
	dbfx.QueryRow(t, `SELECT c.parent_id::text FROM ask_recovery_notice n JOIN comment c ON c.id = n.comment_id WHERE n.event_id = $1`, event).Scan(&parent)
	return parent
}

func memberRoot(t *testing.T, f askGuardCommentFixture, content string) string {
	t.Helper()
	return dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "member", "author_id": f.humanID, "content": content})
}

// Item 4: a refused reply under an existing thread keeps its parent, and the
// notice joins that thread, though the run has no earlier comment.
func TestAskRecoveryNoticeJoinsThreadOfTheRefusedReply(t *testing.T) {
	f := dedupeFixture(t)
	root := memberRoot(t, f, "Root thread.")
	f.post(t, map[string]any{"content": "Please decide whether to waive or rewrite it: " + f.mention(), "parent_id": root}).Want(http.StatusUnprocessableEntity)
	event := openBlockEventID(t, f)
	f.endRun(t)
	deliverRecoveries(t)

	if parent := noticeParent(t, event); parent == nil || *parent != root {
		t.Fatalf("notice parent = %v, want the thread root %s", parent, root)
	}
}

// With no explicit parent, the notice joins the newest open thread that tags
// the member, not the thread of an unrelated reply the run wrote last.
func TestAskRecoveryNoticeJoinsLatestOpenMemberThread(t *testing.T) {
	f := dedupeFixture(t)
	root := memberRoot(t, f, "Root thread.")
	other := memberRoot(t, f, "Unrelated thread.")
	otherTask := dbfx.Task(t, f.agentID, map[string]any{"issue_id": f.issueID, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "agent", "author_id": f.agentID, "source_task_id": otherTask, "parent_id": root, "content": "Earlier FYI " + f.mention()})
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "agent", "author_id": f.agentID, "source_task_id": f.taskID, "parent_id": other, "content": "Unrelated reply."})
	f.memberAnswers(t) // the earlier ping is answered, so the new ask is sent
	event := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "A question for the member.")
	f.endRun(t)
	deliverRecoveries(t)

	if parent := noticeParent(t, event); parent == nil || *parent != root {
		t.Fatalf("notice parent = %v, want the member thread %s", parent, root)
	}
}

// An earlier recovery notice for the member makes its thread an ask thread even
// though its text tags nobody.
func TestAskRecoveryNoticeJoinsThreadOfEarlierNotice(t *testing.T) {
	f := dedupeFixture(t)
	first := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "First question for the member.")
	f.endRun(t)
	deliverRecoveries(t)
	var noticeComment string
	dbfx.QueryRow(t, `SELECT comment_id::text FROM ask_recovery_notice WHERE event_id = $1`, first).Scan(&noticeComment)
	dbfx.Exec(t, `UPDATE ask_recovery_notice SET delivered_at = delivered_at - interval '1 minute' WHERE event_id = $1`, first)
	f.memberAnswers(t)
	other := memberRoot(t, f, "Unrelated thread.")
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issueID, "author_type": "agent", "author_id": f.agentID, "source_task_id": f.taskID, "parent_id": other, "content": "Unrelated reply."})
	second := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "Second question for the member.")
	deliverRecoveries(t)

	if parent := noticeParent(t, second); parent == nil || *parent != noticeComment {
		t.Fatalf("notice parent = %v, want the earlier notice thread %s", parent, noticeComment)
	}
}

// A run that only wrote top-level comments, with no thread for the member, keeps
// the notice a new thread.
func TestAskRecoveryNoticeStaysTopLevelWithoutAThread(t *testing.T) {
	f := dedupeFixture(t)
	event := insertRepairEvent(t, f.intentFixture, f.taskID, "comment_ask", f.humanID, "A question for the member.")
	f.endRun(t)
	deliverRecoveries(t)
	if parent := noticeParent(t, event); parent != nil {
		t.Fatalf("notice parent = %s, want none", *parent)
	}
}
