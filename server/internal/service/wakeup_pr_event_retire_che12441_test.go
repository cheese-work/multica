package service

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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
	t.Run("open PR is untouched", func(t *testing.T) {
		e := newPREventEnv(t)
		e.endWhileDelivering(t)

		queue(t, e)

		if got := e.status(t); got == "superseded" {
			t.Fatal("an event of an open PR was retired")
		}
	})
}

// CHE-12441 review: an issue in the closed category takes no PR wake, and the
// bridge used to select its waiting events on every tick only to skip them.
// They are now out of the candidate set, kept as they are, and delivered once
// the issue reopens.
func TestCHE12441ClosedIssueEventsWaitForReopen(t *testing.T) {
	for _, tc := range []struct{ name, status, custom string }{
		{name: "built-in cancelled", status: "cancelled"},
		{name: "custom closed status", status: "che12441_shelved", custom: "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPREventEnv(t)
			e.endWhileDelivering(t)
			if tc.custom != "" {
				e.f.Exec(t, `INSERT INTO issue_status (workspace_id,key,name,description,category,color,position) VALUES ($1,$2,$2,'',$3,'#ff0000',1000)`, e.f.WorkspaceID, tc.status, tc.custom)
				e.f.Cleanup(t, `DELETE FROM issue_status WHERE workspace_id=$1 AND key=$2`, e.f.WorkspaceID, tc.status)
			}
			if !e.candidate(t) {
				t.Fatal("setup: the event of an open issue is not a bridge candidate")
			}
			e.f.Exec(t, `UPDATE issue SET status=$2 WHERE id=$1`, e.issue, tc.status)

			if e.candidate(t) {
				t.Fatalf("the event of an issue in status %q (closed category) is still a bridge candidate", tc.status)
			}
			e.tickAll(t, e.s)
			if got := e.status(t); got != "next_turn" {
				t.Fatalf("event is %q while the issue is closed, want it kept as next_turn", got)
			}
			if e.tasks(t, SystemRulePRAttention) != 0 || e.pending(t, SystemRulePRAttention) != 0 {
				t.Fatal("a closed issue was woken or queued for its PR event")
			}

			e.f.Exec(t, `UPDATE issue SET status='todo' WHERE id=$1`, e.issue)
			if !e.candidate(t) {
				t.Fatal("the event is not a bridge candidate after the issue reopened")
			}
			e.tickAll(t, &IssueWakeupService{Tasks: e.s.Tasks})
			if e.tasks(t, SystemRulePRAttention) != 1 || !strings.Contains(e.attentionNote(t), "head_changed") {
				t.Fatalf("the reopened issue was not woken with its PR event: runs %d, event %q", e.tasks(t, SystemRulePRAttention), e.status(t))
			}
		})
	}
}

// candidate reports whether the bridge's read selects the env's event.
func (e prEventEnv) candidate(t *testing.T) bool {
	t.Helper()
	rows, err := e.f.q.ListNextTurnPREvents(context.Background(), db.ListNextTurnPREventsParams{
		WorkspaceIds: []pgtype.UUID{parseTestUUID(t, e.f.WorkspaceID)}, RowLimit: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if util.UUIDToString(r.ID) == e.event {
			return true
		}
	}
	return false
}
