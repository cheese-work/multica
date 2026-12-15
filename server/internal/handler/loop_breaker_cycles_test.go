package handler

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12369: three in_progress -> blocked cycles within 60 minutes on an
// unchanged PR head hold the issue with an infra reason. A changed head resets
// the count.

var cycleCasePR atomic.Int64

// cycleCase is a loop-breaker case whose issue was linked to a PR at one known
// head three hours ago, before any cycle the tests seed.
func cycleCase(t *testing.T, installationID int64) budgetCase {
	t.Helper()
	c := loopCase(t, installationID)
	prID := dbfx.Insert(t, "github_pull_request", testutil.Cols{
		"workspace_id": testWorkspaceID, "installation_id": installationID, "repo_owner": "cycle-owner", "repo_name": "cycle-repo",
		"pr_number": 120000 + cycleCasePR.Add(1), "title": "cycle PR", "state": "open", "html_url": "https://example.test/pr",
		"pr_created_at": time.Now(), "pr_updated_at": time.Now(), "head_sha": "aaaa1111",
	})
	dbfx.InsertNoID(t, "issue_pull_request", testutil.Cols{"issue_id": c.issueID, "pull_request_id": prID, "linked_at": time.Now().Add(-3 * time.Hour)},
		"issue_id = $1 AND pull_request_id = $2", c.issueID, prID)
	dbfx.Cleanup(t, `DELETE FROM issue_pr_event WHERE issue_id = $1`, c.issueID)
	return c
}

// seedBlockedCycles records n in_progress -> blocked moves, each age old.
func seedBlockedCycles(t *testing.T, c budgetCase, n int, age time.Duration) {
	t.Helper()
	for i := 0; i < n; i++ {
		at := time.Now().Add(-age).Add(time.Duration(i) * time.Second)
		dbfx.Insert(t, "activity_log", testutil.Cols{
			"workspace_id": testWorkspaceID, "issue_id": c.issueID, "actor_type": "agent", "actor_id": c.agentID,
			"action": "status_changed", "details": testutil.Raw(`'{"from":"in_progress","to":"blocked"}'::jsonb`), "created_at": at,
		})
	}
}

// seedHeadChange records a PR head change at the given age.
func seedHeadChange(t *testing.T, c budgetCase, age time.Duration) {
	t.Helper()
	var prID string
	dbfx.QueryRow(t, `SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1`, c.issueID).Scan(&prID)
	at := time.Now().Add(-age)
	dbfx.Insert(t, "issue_pr_event", testutil.Cols{
		"workspace_id": testWorkspaceID, "issue_id": c.issueID, "pull_request_id": prID, "kind": "head_changed",
		"head_sha": "bbbb2222", "observed_at": at, "dedupe_key": fmt.Sprintf("cycle-%s-%d", c.issueID, at.UnixNano()), "created_at": at,
	})
}

func (c budgetCase) blockedReason(t *testing.T) string {
	t.Helper()
	var reason string
	dbfx.QueryRow(t, `SELECT COALESCE(metadata->>'blocked_reason','') FROM issue WHERE id = $1`, c.issueID).Scan(&reason)
	return reason
}

func TestLoopBreakerThreeBlockedCyclesOnUnchangedHeadHoldsWithInfraReason(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369001)
	seedBlockedCycles(t, c, 3, 20*time.Minute)

	e := c.tripped(t)
	if !e.Infra || e.Cycles != 3 {
		t.Fatalf("event = %+v, want Infra with 3 cycles", e)
	}
	testHandler.onLoopBreakerTripped(context.Background(), e)

	if got := c.status(t); got != "blocked" {
		t.Fatalf("issue is %s, want blocked", got)
	}
	reason := c.blockedReason(t)
	if !strings.HasPrefix(reason, "infra: loop-breaker: 3 in_progress to blocked cycles in 60 min") {
		t.Fatalf("blocked_reason = %q, want an infra loop-breaker reason", reason)
	}
	var body string
	dbfx.QueryRow(t, `SELECT content FROM comment WHERE issue_id=$1 AND author_type='system' AND content LIKE '%Loop breaker%'`, c.issueID).Scan(&body)
	for _, want := range []string{"infra", "unchanged PR head", "PR head"} {
		if !strings.Contains(body, want) {
			t.Fatalf("notice %q lacks %q", body, want)
		}
	}
	if strings.Contains(body, "mention://agent/") {
		t.Fatalf("hold notice mentions an agent, which would start a run: %q", body)
	}
}

func TestLoopBreakerHoldReasonIsRewrittenOnAnAlreadyBlockedIssue(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369002)
	seedBlockedCycles(t, c, 3, 20*time.Minute)
	e := c.tripped(t)
	dbfx.Exec(t, `UPDATE issue SET status='blocked', metadata = COALESCE(metadata,'{}'::jsonb) || '{"blocked_reason":"waiting"}'::jsonb WHERE id=$1`, c.issueID)

	testHandler.onLoopBreakerTripped(context.Background(), e)
	if got := c.blockedReason(t); !strings.HasPrefix(got, "infra: loop-breaker:") {
		t.Fatalf("blocked_reason = %q, want the infra hold reason", got)
	}
}

func TestLoopBreakerTwoBlockedCyclesDoNotHold(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369003)
	seedBlockedCycles(t, c, 2, 20*time.Minute)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused after 2 cycles: %v", err)
	}
}

func TestLoopBreakerChangedHeadResetsBlockedCycles(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369004)
	seedBlockedCycles(t, c, 3, 40*time.Minute)
	seedHeadChange(t, c, 10*time.Minute)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused although the PR head changed after the cycles: %v", err)
	}
}

func TestLoopBreakerCyclesAfterHeadChangeStillCount(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369005)
	seedHeadChange(t, c, 50*time.Minute)
	seedBlockedCycles(t, c, 3, 20*time.Minute)
	if e := c.tripped(t); !e.Infra || e.Cycles != 3 {
		t.Fatalf("event = %+v, want Infra with 3 cycles after the head change", e)
	}
}

func TestLoopBreakerBlockedCyclesOlderThanWindowDoNotCount(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369006)
	seedBlockedCycles(t, c, 3, 61*time.Minute)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused for cycles older than 60 minutes: %v", err)
	}
}

func TestLoopBreakerBlockedCyclesWithoutLinkedPRDoNotHold(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := loopCase(t, 12369007)
	seedBlockedCycles(t, c, 3, 20*time.Minute)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused with no PR head to hold unchanged: %v", err)
	}
}

func TestLoopBreakerCycleLimitCanBeTurnedOff(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	t.Setenv("MULTICA_LOOP_BREAKER_MAX_CYCLES", "0")
	c := cycleCase(t, 12369008)
	seedBlockedCycles(t, c, 5, 20*time.Minute)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused with the cycle limit off: %v", err)
	}
}

// Cycles before the PR was linked say nothing about its head: a brand-new link
// never starts at the limit.
func TestLoopBreakerCyclesBeforeThePRWasLinkedDoNotCount(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369009)
	seedBlockedCycles(t, c, 3, 30*time.Minute)
	dbfx.Exec(t, `UPDATE issue_pull_request SET linked_at = now() - interval '5 minutes' WHERE issue_id = $1`, c.issueID)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused for cycles that predate the PR link: %v", err)
	}
}

// A linked PR whose head is not known has no head to hold unchanged.
func TestLoopBreakerCyclesOnAPRWithoutAKnownHeadDoNotHold(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := cycleCase(t, 12369010)
	seedBlockedCycles(t, c, 3, 20*time.Minute)
	dbfx.Exec(t, `UPDATE github_pull_request SET head_sha = '' WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, c.issueID)
	if err := c.enqueue(t); err != nil {
		t.Fatalf("run refused with no known PR head: %v", err)
	}
}
