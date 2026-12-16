package handler

import (
	"net/http"
	"strings"
	"testing"
)

// A4 (CHE-7292): a comment with --ask <member> or a move with --waiting-on
// member:<id> is a typed ask. The addressed member gets one ask_recovery notice
// through the leased recovery pass once the run ends, whatever the S4 and S5
// modes say about untyped asks. Delivery is idempotent per comment and per move.

const typedAskText = "Cheese, please pick option A or B so the work can continue."

func typedAskFixture(t *testing.T) askGuardCommentFixture {
	t.Helper()
	f := newWaitingMoveFixture(t)
	dbfx.Cleanup(t, `DELETE FROM ask_recovery_notice WHERE issue_id = $1`, f.issueID)
	return f
}

func (f askGuardCommentFixture) endRun(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, f.taskID)
}

func (f askGuardCommentFixture) notices(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM ask_recovery_notice WHERE issue_id = $1 AND member_id = $2 AND state = 'delivered'`, f.issueID, f.humanID)
}

func TestTypedAskCommentSendsOneNotice(t *testing.T) {
	setWaitingAudienceMode(t, "warn")
	f := typedAskFixture(t)
	f.setStatus(t, "in_review")
	f.post(t, map[string]any{"content": typedAskText, "ask": f.humanID}).Want(http.StatusCreated)
	f.endRun(t)
	deliverRecoveries(t)
	deliverRecoveries(t)

	if n := f.notices(t); n != 1 {
		t.Fatalf("notices = %d, want 1", n)
	}
	if got := noticeMessages(t, f.humanID); got != 1 {
		t.Fatalf("DM messages = %d, want 1", got)
	}
	if got := noticeInbox(t, f.humanID, f.issueID); got != 1 {
		t.Fatalf("inbox items = %d, want 1", got)
	}
	var content string
	dbfx.QueryRow(t, `SELECT m.content FROM chat_message m JOIN chat_session s ON s.id = m.chat_session_id WHERE s.creator_id = $1 AND m.message_kind = 'ask_recovery'`, f.humanID).Scan(&content)
	if !strings.Contains(content, typedAskText) {
		t.Fatalf("notice does not quote the ask:\n%s", content)
	}
}

func TestTypedAskNoticeOncePerUnansweredAsk(t *testing.T) {
	setWaitingAudienceMode(t, "warn")
	f := typedAskFixture(t)
	f.setStatus(t, "in_review")
	f.post(t, map[string]any{"content": typedAskText, "ask": f.humanID}).Want(http.StatusCreated)
	f.post(t, map[string]any{"content": typedAskText + " Second question.", "ask": f.humanID}).Want(http.StatusCreated)
	f.post(t, map[string]any{"content": "FYI only", "no_ask": true}).Want(http.StatusCreated)
	f.endRun(t)
	deliverRecoveries(t)
	deliverRecoveries(t)

	if n := f.notices(t); n != 1 {
		t.Fatalf("notices = %d, want 1 (one tag per unanswered ask: the second --ask rides the first notice, --no-ask sends none)", n)
	}
}

func TestTypedAskNoticeWaitsForTheRunToEnd(t *testing.T) {
	setWaitingAudienceMode(t, "warn")
	f := typedAskFixture(t)
	f.setStatus(t, "in_review")
	f.post(t, map[string]any{"content": typedAskText, "ask": f.humanID}).Want(http.StatusCreated)
	deliverRecoveries(t)
	if n := f.notices(t); n != 0 {
		t.Fatalf("notices before the run ended = %d, want 0", n)
	}
	f.endRun(t)
	deliverRecoveries(t)
	if n := f.notices(t); n != 1 {
		t.Fatalf("notices after the run ended = %d, want 1", n)
	}
}

func TestTypedAskNoticeOffWhenSwitchOff(t *testing.T) {
	f := typedAskFixture(t)
	f.setStatus(t, "in_review")
	f.post(t, map[string]any{"content": typedAskText, "ask": f.humanID}).Want(http.StatusCreated)
	f.endRun(t)
	deliverRecoveries(t)
	if n := f.notices(t); n != 0 {
		t.Fatalf("notices with waiting_audience_guard off = %d, want 0", n)
	}
}

func TestTypedWaitingMoveSendsOneNotice(t *testing.T) {
	setWaitingOnMode(t, "warn")
	f := typedAskFixture(t)
	f.move(t, "in_review", map[string]any{"waiting_on": "member:" + f.humanID}).Want(http.StatusOK)
	// The same request again is a no-op move and must not add a notice.
	f.move(t, "in_review", map[string]any{"waiting_on": "member:" + f.humanID}).Want(http.StatusOK)
	f.endRun(t)
	deliverRecoveries(t)
	deliverRecoveries(t)

	if n := f.notices(t); n != 1 {
		t.Fatalf("notices = %d, want 1", n)
	}
	var content string
	dbfx.QueryRow(t, `SELECT m.content FROM chat_message m JOIN chat_session s ON s.id = m.chat_session_id WHERE s.creator_id = $1 AND m.message_kind = 'ask_recovery'`, f.humanID).Scan(&content)
	if !strings.Contains(content, "in_review") {
		t.Fatalf("notice does not name the status:\n%s", content)
	}
}

func TestTypedWaitingMoveNoneSendsNothing(t *testing.T) {
	setWaitingOnMode(t, "warn")
	f := typedAskFixture(t)
	f.move(t, "in_review", map[string]any{"waiting_on": "none"}).Want(http.StatusOK)
	f.endRun(t)
	deliverRecoveries(t)
	if n := f.notices(t); n != 0 {
		t.Fatalf("notices for --waiting-on none = %d, want 0", n)
	}
}

// A failed notice write rolls the move back, so a retry sees the status change
// again and records the notice. Without this the move would succeed and the
// notice would be lost for good.
func TestTypedWaitingMoveNoticeFailureRollsBackTheMove(t *testing.T) {
	setWaitingOnMode(t, "warn")
	f := typedAskFixture(t)
	before := f.status(t)
	dbfx.Exec(t, `CREATE OR REPLACE FUNCTION fail_wait_notice() RETURNS trigger AS $$
		BEGIN
			IF NEW.operation_kind = 'wait_notice' THEN RAISE EXCEPTION 'injected notice failure'; END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql`)
	dbfx.Exec(t, `CREATE TRIGGER fail_wait_notice BEFORE INSERT ON ask_guard_event FOR EACH ROW EXECUTE FUNCTION fail_wait_notice()`)
	dropped := false
	dropFault := func() {
		if !dropped {
			dropped = true
			dbfx.Exec(t, `DROP TRIGGER fail_wait_notice ON ask_guard_event`)
		}
	}
	t.Cleanup(func() {
		dropFault()
		dbfx.Exec(t, `DROP FUNCTION IF EXISTS fail_wait_notice()`)
	})

	if resp := f.move(t, "in_review", map[string]any{"waiting_on": "member:" + f.humanID}); resp.Code < 500 {
		t.Fatalf("move with a failing notice write returned %d %s, want a server error", resp.Code, resp.Body.String())
	}
	if got := f.status(t); got != before {
		t.Fatalf("status after the failed move = %q, want %q (rolled back)", got, before)
	}

	dropFault()
	f.move(t, "in_review", map[string]any{"waiting_on": "member:" + f.humanID}).Want(http.StatusOK)
	f.endRun(t)
	deliverRecoveries(t)
	deliverRecoveries(t)
	if n := f.notices(t); n != 1 {
		t.Fatalf("notices after the retry = %d, want 1", n)
	}
}
