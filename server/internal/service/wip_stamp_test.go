package service

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12943: the issue_wip_stamp trigger stamps an issue's owner and start time
// when it enters a started lifecycle category and keeps the stamp until it
// leaves the category. These tests write the status with plain SQL, the way a
// writer that bypasses the handlers does, against real Postgres.

type wipStamp struct {
	owner string
	at    string
}

func (f *wipFixture) stamp(t *testing.T, issueID string) wipStamp {
	t.Helper()
	var owner, at *string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT wip_owner_id::text, wip_started_at::text FROM issue WHERE id = $1`, issueID).Scan(&owner, &at); err != nil {
		t.Fatal(err)
	}
	var s wipStamp
	if owner != nil {
		s.owner = *owner
	}
	if at != nil {
		s.at = *at
	}
	return s
}

func TestWIPStampFollowsTheStartedCategory(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	owner := util.UUIDToString(f.agentID)
	issue := f.issue(t, "work", "todo")
	if s := f.stamp(t, issue); s.at != "" || s.owner != "" {
		t.Fatalf("unstarted issue is stamped: %+v", s)
	}

	f.fx.Exec(t, `UPDATE issue SET status = 'in_progress' WHERE id = $1`, issue)
	started := f.stamp(t, issue)
	if started.owner != owner || started.at == "" {
		t.Fatalf("started issue stamp = %+v, want owner %s and a time", started, owner)
	}

	// Review, a handoff to another agent, a blocked wait and a merge-pending
	// status keep the owner and the start time.
	runtimeB := f.fx.Runtime(t, "wip-stamp-runtime-b", testutil.Cols{"visibility": "public"})
	agentB := f.fx.Agent(t, "wip-stamp-agent-b", runtimeB)
	for _, status := range []string{"in_review", "blocked", "in_progress"} {
		f.fx.Exec(t, `UPDATE issue SET status = $2, assignee_type = 'agent', assignee_id = $3 WHERE id = $1`, issue, status, agentB)
		if got := f.stamp(t, issue); got != started {
			t.Fatalf("after %s with a new assignee, stamp = %+v, want unchanged %+v", status, got, started)
		}
	}

	// Done clears; starting again is a new start.
	f.fx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, issue)
	if s := f.stamp(t, issue); s.at != "" || s.owner != "" {
		t.Fatalf("done issue keeps its stamp: %+v", s)
	}
	f.fx.Exec(t, `UPDATE issue SET status = 'in_progress' WHERE id = $1`, issue)
	if s := f.stamp(t, issue); s.owner != agentB || s.at == started.at {
		t.Fatalf("restart stamp = %+v, want owner %s (the assignee now) and a new time", s, agentB)
	}

	// Back to an unstarted status releases the slot too.
	f.fx.Exec(t, `UPDATE issue SET status = 'backlog' WHERE id = $1`, issue)
	if s := f.stamp(t, issue); s.at != "" {
		t.Fatalf("parked issue keeps its stamp: %+v", s)
	}
}

func TestWIPStampOnInsertAndWithoutAnOwner(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	direct := f.issue(t, "created started", "in_progress")
	if s := f.stamp(t, direct); s.owner != util.UUIDToString(f.agentID) || s.at == "" {
		t.Fatalf("issue created in a started status: %+v", s)
	}
	unassigned := f.fx.Issue(t, "no owner", testutil.Cols{"status": "in_progress"})
	if s := f.stamp(t, unassigned); s.at == "" || s.owner != "" {
		t.Fatalf("unassigned started issue: %+v, want a start time and no owner", s)
	}
	member := f.fx.Issue(t, "member owned", testutil.Cols{"status": "in_progress", "assignee_type": "member", "assignee_id": f.fx.UserID})
	if s := f.stamp(t, member); s.owner != "" {
		t.Fatalf("a member-assigned issue has agent owner %q", s.owner)
	}
}

// The category, not the status key, decides: a custom started status stamps,
// a custom unstarted or done one does not.
func TestWIPStampByCategoryForCustomStatuses(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	for key, category := range map[string]string{"wip_started": "started", "wip_unstarted": "unstarted", "wip_done": "done", "wip_closed": "closed"} {
		f.fx.Insert(t, "issue_status", testutil.Cols{
			"workspace_id": f.fx.WorkspaceID, "key": key, "name": key, "category": category, "color": "#112233",
		})
	}
	issue := f.issue(t, "custom", "todo")
	for status, stamped := range map[string]bool{"wip_started": true, "wip_unstarted": false, "wip_done": false, "wip_closed": false} {
		f.fx.Exec(t, `UPDATE issue SET status = 'todo' WHERE id = $1`, issue)
		f.fx.Exec(t, `UPDATE issue SET status = $2 WHERE id = $1`, issue, status)
		if got := f.stamp(t, issue).at != ""; got != stamped {
			t.Fatalf("status %s: stamped = %v, want %v", status, got, stamped)
		}
	}
}

// The migration backfills issues that were started before the trigger existed:
// the owner is the assignee agent, the time is the last update.
func TestWIPStampBackfill(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	started := f.issue(t, "already started", "in_progress")
	todo := f.issue(t, "not started", "todo")
	f.fx.Exec(t, `UPDATE issue SET wip_owner_id = NULL, wip_started_at = NULL WHERE id = ANY($1::uuid[])`, []string{started, todo})

	raw, err := os.ReadFile("../../migrations/99zzzz84_issue_wip_owner_stamp.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, backfill, ok := strings.Cut(string(raw), "\nUPDATE issue\n")
	if !ok {
		t.Fatal("migration has no backfill UPDATE")
	}
	f.fx.Exec(t, "UPDATE issue\n"+backfill)

	if s := f.stamp(t, started); s.owner != util.UUIDToString(f.agentID) || s.at == "" {
		t.Fatalf("backfilled started issue: %+v", s)
	}
	if s := f.stamp(t, todo); s.at != "" {
		t.Fatalf("backfill stamped an unstarted issue: %+v", s)
	}
}
