package handler

import (
	"context"
	"errors"
	"strings"
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12800 review round 2: a move that wrote nothing must keep its retry and
// its reason while the issue still qualifies.

func TestPRMergeMoveStillOwed(t *testing.T) {
	prev := db.Issue{Status: "in_review"}
	cases := []struct {
		name  string
		cur   string
		state string
		open  int
		want  bool
	}{
		{"edited only", "in_review", prAutoCompleteAllMerged, 0, true},
		{"moved on", "merged", prAutoCompleteAllMerged, 0, false},
		{"status changed elsewhere", "blocked", prAutoCompleteAllMerged, 0, false},
		{"a PR reopened", "in_review", prAutoCompleteWaiting, 0, false},
		{"a child opened", "in_review", prAutoCompleteAllMerged, 1, false},
	}
	for _, c := range cases {
		if got := prMergeMoveStillOwed(prev, db.Issue{Status: c.cur}, c.state, c.open); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// missedMoveCase is an in_review issue on a workflow whose merged step has a
// handler, with a merged PR, reset to in_review so the move is owed again. It
// returns a snapshot taken before the concurrent edit that the test applies.
func missedMoveCase(t *testing.T, installationID int64) (issueID string, stale db.Issue, d prAutoCompleteDecision) {
	t.Helper()
	secret := "che12800-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	firePRWebhook(t, secret, installationID, 1, identifier+": work", "", "feat/che12800", "merged")
	wantHandedOff(t, issueID, agentID)
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET status='in_review', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, issueID); err != nil {
		t.Fatal(err)
	}
	upsertOwed(t, issueID)
	ctx := context.Background()
	stale, err := testHandler.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: parseUUID(issueID), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	if d, err = testHandler.decidePRAutoComplete(ctx, ws, stale, nil); err != nil || d.State != prAutoCompleteAllMerged {
		t.Fatalf("decision: %+v, %v; want all_merged", d, err)
	}
	return issueID, stale, d
}

func owedLastError(t *testing.T, issueID string) (found bool, lastError string) {
	t.Helper()
	err := testPool.QueryRow(context.Background(),
		`SELECT COALESCE(last_error,'') FROM issue_wakeup WHERE issue_id=$1 AND system_rule='pr_merge_owed'`, issueID).Scan(&lastError)
	return err == nil, lastError
}

// A title edit between the decision and the write bumps the revision, so the
// move writes nothing. The owed row must survive with the reason, the read
// model must show it, and the next attempt must move the issue and clear both.
func TestPRMergeMissedMoveKeepsRetryAndReason(t *testing.T) {
	fixtureOwed(t)
	issueID, stale, d := missedMoveCase(t, 12800002)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE issue SET title='edited', revision=revision+1 WHERE id=$1`, issueID); err != nil {
		t.Fatal(err)
	}

	err := testHandler.runPRMergeOwed(ctx, parseUUID(testWorkspaceID), parseUUID(issueID), func(ctx context.Context) error {
		return testHandler.handOffPRMerge(ctx, stale, d)
	})
	if !errors.Is(err, errPRMergeMoveMissed) {
		t.Fatalf("a missed move on a qualifying issue must fail the attempt, got %v", err)
	}
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "in_review" {
		t.Fatalf("status = %q, want in_review (nothing moved)", status)
	}
	if found, msg := owedLastError(t, issueID); !found || !strings.Contains(msg, "will be retried") {
		t.Fatalf("owed row found=%v last_error=%q, want the row kept with the reason", found, msg)
	}
	got := prAutoCompleteStateForTest(t, issueID)
	if got.State != prAutoCompleteAllMerged || got.BlockedReason != prAutoCompleteBlockedFailed || !strings.Contains(got.BlockedMessage, "retried") {
		t.Fatalf("read model = %+v, want all_merged blocked by the recorded failure", got)
	}

	if err := testHandler.runPRMergeOwed(ctx, parseUUID(testWorkspaceID), parseUUID(issueID), func(ctx context.Context) error {
		return testHandler.autoCompleteIssue(ctx, parseUUID(testWorkspaceID), parseUUID(issueID), nil)
	}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "merged" {
		t.Fatalf("status = %q after the retry, want merged", status)
	}
	if found, _ := owedLastError(t, issueID); found {
		t.Fatal("the owed row must be deleted after one successful handoff")
	}
	if got := prAutoCompleteStateForTest(t, issueID); got.BlockedReason != "" {
		t.Fatalf("one successful handoff must clear the reason, got %+v", got)
	}
}

// A writer that moved the issue wins: no failure, and the debt settles.
func TestPRMergeMissedMoveRespectsInterveningStatus(t *testing.T) {
	fixtureOwed(t)
	issueID, stale, d := missedMoveCase(t, 12800003)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE issue SET status='blocked', revision=revision+1 WHERE id=$1`, issueID); err != nil {
		t.Fatal(err)
	}
	err := testHandler.runPRMergeOwed(ctx, parseUUID(testWorkspaceID), parseUUID(issueID), func(ctx context.Context) error {
		return testHandler.handOffPRMerge(ctx, stale, d)
	})
	if err != nil {
		t.Fatalf("an issue someone moved is theirs: want nil, got %v", err)
	}
	if found, _ := owedLastError(t, issueID); found {
		t.Fatal("the owed row must settle when the issue moved on")
	}
}

// The child path: a parent held open by children reads open_children; a failed
// re-run after the last child closes lands on the owed row instead of the log,
// and the next real attempt moves the parent and clears it.
func TestPRMergeChildClosureFailureIsPersistedAndRetried(t *testing.T) {
	fixtureOwed(t)
	const installationID int64 = 12800004
	c := newPRChildCase(t, installationID, false, true)
	firePRWebhook(t, c.secret, installationID, 41, c.parentIdentifier+": work", "", "feat/che12800-children", "merged")
	if got := prAutoCompleteStateForTest(t, c.parentID); got.BlockedReason != prAutoCompleteBlockedChildren {
		t.Fatalf("parent with open children = %+v, want blocked by open_children", got)
	}
	c.childDone(t, 0)
	ctx := context.Background()
	boom := errors.New("status write: the move was refused")
	testHandler.owePRMergeRetry(ctx, parseUUID(testWorkspaceID), parseUUID(c.parentID), boom)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue_wakeup WHERE issue_id=$1 AND system_rule='pr_merge_owed'`, c.parentID)
	})
	if found, msg := owedLastError(t, c.parentID); !found || !strings.Contains(msg, "move was refused") {
		t.Fatalf("owed row found=%v last_error=%q, want the failed attempt persisted", found, msg)
	}
	c.childDone(t, 1) // the last child closes: the parent's decision re-runs
	if got := c.parentStatus(t); got != "merged" {
		t.Fatalf("parent = %q after the last child closed, want merged", got)
	}
	if found, _ := owedLastError(t, c.parentID); found {
		t.Fatal("the owed row must be deleted once the parent moved")
	}
}
