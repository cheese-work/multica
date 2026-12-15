package handler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// pingPongCase is a blocked issue whose workflow hands blocked to an agent, in
// a workspace with run_guards.pingpong set to mode.
func pingPongCase(t *testing.T, installationID int64, mode string) budgetCase {
	t.Helper()
	c := newBudgetCase(t, installationID, recoverySteps(seededReadyAgentID(t)), 1000)
	var previous string
	dbfx.QueryRow(t, `SELECT settings::text FROM workspace WHERE id=$1`, testWorkspaceID).Scan(&previous)
	dbfx.Exec(t, `UPDATE workspace SET settings = COALESCE(settings,'{}') || jsonb_build_object('run_guards', jsonb_build_object('pingpong', $2::text)) WHERE id=$1`, testWorkspaceID, mode)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `UPDATE workspace SET settings=$2::jsonb WHERE id=$1`, testWorkspaceID, previous)
	})
	dbfx.Exec(t, `UPDATE issue SET status='blocked' WHERE id=$1`, c.issueID)
	return c
}

func (c budgetCase) move(t *testing.T, from, to string, age time.Duration) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details, created_at)
		VALUES ($1, $2, 'agent', $3, 'status_changed', jsonb_build_object('from', $4::text, 'to', $5::text), now() - $6::interval)`,
		testWorkspaceID, c.issueID, c.agentID, from, to, age.String())
}

func (c budgetCase) stalled(t *testing.T) (label bool, reason string) {
	t.Helper()
	label = dbfx.Count(t, `SELECT count(*) FROM issue_to_label il JOIN issue_label l ON l.id = il.label_id WHERE il.issue_id=$1 AND l.name='stalled'`, c.issueID) == 1
	dbfx.QueryRow(t, `SELECT COALESCE(metadata->>'stalled_reason','') FROM issue WHERE id=$1`, c.issueID).Scan(&reason)
	return label, reason
}

func TestPingPongBlockRefusesBlockedHandlerRunAndStampsStalled(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := pingPongCase(t, 12608001, "block")
	c.move(t, "in_progress", "blocked", 5*time.Hour)
	c.move(t, "blocked", "in_progress", 4*time.Hour)
	c.move(t, "in_progress", "blocked", time.Hour)

	err := c.enqueue(t)
	if !errors.Is(err, service.ErrPingPong) {
		t.Fatalf("run = %v, want ErrPingPong", err)
	}
	if !errors.Is(err, service.ErrRunBudgetExhausted) {
		t.Fatalf("ErrPingPong must be a refusal every enqueue caller already handles, got %v", err)
	}
	label, reason := waitStalled(t, c)
	if !label || reason == "" {
		t.Fatalf("stalled label = %v, reason = %q", label, reason)
	}
	if got := c.status(t); got != "blocked" {
		t.Fatalf("issue is %s, want blocked", got)
	}
}

func waitStalled(t *testing.T, c budgetCase) (bool, string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		label, reason := c.stalled(t)
		if (label && reason != "") || time.Now().After(deadline) {
			return label, reason
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPingPongOneCycleStarts(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := pingPongCase(t, 12608002, "block")
	c.move(t, "in_progress", "blocked", time.Hour)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("first blocked run refused: %v", err)
	}
}

func TestPingPongProgressBetweenCyclesResets(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for name, progress := range map[string]func(c budgetCase){
		"forward status": func(c budgetCase) { c.move(t, "in_progress", "in_review", 3*time.Hour) },
		"new PR": func(c budgetCase) {
			pr := dbfx.Insert(t, "github_pull_request", testutil.Cols{
				"workspace_id": testWorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r", "pr_number": 1,
				"title": "t", "state": "open", "html_url": "u", "pr_created_at": time.Now(), "pr_updated_at": time.Now(),
			})
			dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id, linked_at) VALUES ($1,$2, now() - interval '3 hours')`, c.issueID, pr)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := pingPongCase(t, 12608003+int64(len(name)), "block")
			c.move(t, "in_progress", "blocked", 5*time.Hour)
			progress(c)
			c.move(t, "in_progress", "blocked", time.Hour)
			if err := c.enqueue(t); err != nil {
				t.Fatalf("run refused after progress: %v", err)
			}
		})
	}
}

// headChanged links a PR to the case's issue and stores a head_changed event.
// The PR has no check suite at all.
func (c budgetCase) headChanged(t *testing.T, age time.Duration) {
	t.Helper()
	pr := c.linkedPR(t, 7)
	dbfx.Exec(t, `INSERT INTO issue_pr_event (workspace_id, issue_id, pull_request_id, kind, head_sha, observed_at, dedupe_key)
		VALUES ($1,$2,$3,'head_changed','new-head', now() - $4::interval, 'head_changed|new-head')`, testWorkspaceID, c.issueID, pr, age.String())
}

// linkedPR links a PR to the case's issue 30 hours ago, before any cycle.
func (c budgetCase) linkedPR(t *testing.T, number int) string {
	t.Helper()
	pr := dbfx.Insert(t, "github_pull_request", testutil.Cols{
		"workspace_id": testWorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r", "pr_number": number,
		"title": "t", "state": "open", "html_url": "u", "pr_created_at": time.Now().Add(-48 * time.Hour), "pr_updated_at": time.Now(),
	})
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id, linked_at) VALUES ($1,$2, now() - interval '30 hours')`, c.issueID, pr)
	return pr
}

func TestPingPongHeadChangeWithoutACheckSuiteResetsTheCount(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := pingPongCase(t, 12608040, "block")
	c.move(t, "in_progress", "blocked", 5*time.Hour)
	c.headChanged(t, 3*time.Hour)
	c.move(t, "in_progress", "blocked", time.Hour)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused after a new PR head: %v", err)
	}
}

func TestPingPongOldHeadSuiteUpdateDoesNotReset(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := pingPongCase(t, 12608041, "block")
	c.move(t, "in_progress", "blocked", 5*time.Hour)
	c.move(t, "in_progress", "blocked", time.Hour)
	pr := c.linkedPR(t, 8)
	dbfx.Exec(t, `INSERT INTO github_pull_request_check_suite (pr_id, suite_id, head_sha, app_id, status, updated_at)
		VALUES ($1, 1, 'old-head', 1, 'completed', now() - interval '30 minutes')`, pr)
	if err := c.enqueue(t); !errors.Is(err, service.ErrPingPong) {
		t.Fatalf("run = %v, want ErrPingPong: a suite update on an old head is not progress", err)
	}
}

func TestPingPongWarnAndOffNeverRefuse(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for i, mode := range []string{"warn", "off"} {
		t.Run(mode, func(t *testing.T) {
			c := pingPongCase(t, 12608020+int64(i), mode)
			c.move(t, "in_progress", "blocked", 5*time.Hour)
			c.move(t, "in_progress", "blocked", time.Hour)
			if err := c.enqueue(t); err != nil {
				t.Fatalf("%s mode refused: %v", mode, err)
			}
			if label, _ := c.stalled(t); label {
				t.Fatalf("%s mode stamped stalled", mode)
			}
		})
	}
}

func TestPingPongIgnoresIssuesThatAreNotBlocked(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := pingPongCase(t, 12608030, "block")
	c.move(t, "in_progress", "blocked", 5*time.Hour)
	c.move(t, "in_progress", "blocked", time.Hour)
	dbfx.Exec(t, `UPDATE issue SET status='in_progress' WHERE id=$1`, c.issueID)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("an in_progress run was refused: %v", err)
	}
}
