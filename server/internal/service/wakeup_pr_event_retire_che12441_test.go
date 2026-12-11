package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

// CHE-12441: ListNextTurnPREvents never selects a conflict, head_changed or
// checks_failed event of a merged or closed PR, but such an event that missed
// the lifecycle stop (stored after it, or before it existed) stayed waiting
// forever: every bridge tick read it again. The settlement pass retires it.
func TestCHE12441BridgeRetiresActionEventsOfClosedPRs(t *testing.T) {
	queue := func(t *testing.T, e prEventEnv) {
		t.Helper()
		// A new service starts its cursor at the beginning of the walk.
		s := &IssueWakeupService{Tasks: e.s.Tasks}
		if err := s.queueNextTurnPREvents(context.Background(), []pgtype.UUID{parseTestUUID(t, e.f.WorkspaceID)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, state := range []string{"merged", "closed"} {
		t.Run("head_changed of a "+state+" PR", func(t *testing.T) {
			e := newPREventEnv(t)
			e.endWhileDelivering(t)
			e.f.Exec(t, `UPDATE github_pull_request SET state=$2 WHERE id=(SELECT pull_request_id FROM issue_pr_event WHERE id=$1)`, e.event, state)

			queue(t, e)

			if got := e.status(t); got != "superseded" {
				t.Fatalf("event is %q, want superseded", got)
			}
			if e.pending(t, SystemRulePRAttention) != 0 {
				t.Fatal("a retired event was queued for a wake")
			}
		})
	}
	t.Run("closed kind of a merged PR stays", func(t *testing.T) {
		e := newPREventEnv(t)
		e.endWhileDelivering(t)
		e.f.Exec(t, `UPDATE issue_pr_event SET kind='closed' WHERE id=$1`, e.event)
		e.f.Exec(t, `UPDATE github_pull_request SET state='merged' WHERE id=(SELECT pull_request_id FROM issue_pr_event WHERE id=$1)`, e.event)

		queue(t, e)

		if got := e.status(t); got == "superseded" {
			t.Fatal("a closed event was retired: it has no lifecycle stop and still wakes the issue")
		}
	})
	t.Run("open PR on a closed issue stays for a reopen", func(t *testing.T) {
		e := newPREventEnv(t)
		e.endWhileDelivering(t)
		e.f.Exec(t, `UPDATE issue SET status='done' WHERE id=$1`, e.issue)

		queue(t, e)

		if got := e.status(t); got != "next_turn" {
			t.Fatalf("event is %q, want next_turn: a reopened issue still takes it", got)
		}
	})
	t.Run("open PR is untouched", func(t *testing.T) {
		e := newPREventEnv(t)
		e.endWhileDelivering(t)

		queue(t, e)

		if got := e.status(t); got == "superseded" {
			t.Fatal("an event of an open PR was retired")
		}
	})
}
