package handler

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// CHE-12800: a fully merged issue that has not moved says why.

func TestPRMergeBlock(t *testing.T) {
	if reason, msg := prMergeBlock("merged", "", 0, ""); reason != "" || msg != "" {
		t.Fatalf("nothing known: want no block, got %q / %q", reason, msg)
	}
	reason, msg := prMergeBlock("merged", "entry condition refused", 0, "")
	if reason != prAutoCompleteBlockedFailed || !strings.Contains(msg, "entry condition refused") || !strings.Contains(msg, "merged") {
		t.Fatalf("recorded failure: got %q / %q", reason, msg)
	}
	reason, msg = prMergeBlock("merged", "", 2, "")
	if reason != prAutoCompleteBlockedChildren || !strings.Contains(msg, "2 child") {
		t.Fatalf("open children: got %q / %q", reason, msg)
	}
	if reason, _ := prMergeBlock("merged", "boom", 3, ""); reason != prAutoCompleteBlockedFailed {
		t.Fatalf("a recorded failure wins over open children, got %q", reason)
	}
	reason, msg = prMergeBlock("done", "", 0, "the outcome evidence is missing")
	if reason != prAutoCompleteBlockedOutcome || !strings.Contains(msg, "outcome evidence") || strings.Contains(msg, "retried") {
		t.Fatalf("outcome gate: got %q / %q, want a reason that promises no retry", reason, msg)
	}
	if reason, _ := prMergeBlock("done", "", 1, "missing"); reason != prAutoCompleteBlockedChildren {
		t.Fatalf("open children come before the outcome gate, got %q", reason)
	}
}

func TestPRAutoCompleteResponseCarriesBlockedReason(t *testing.T) {
	d := prAutoCompleteDecision{State: prAutoCompleteAllMerged, Target: "merged", BlockedReason: prAutoCompleteBlockedFailed, BlockedMessage: "boom"}
	resp := prAutoCompleteToResponse(d)
	if resp.BlockedReason != prAutoCompleteBlockedFailed || resp.BlockedMessage != "boom" {
		t.Fatalf("response dropped the block: %+v", resp)
	}
}

// The real path: a merged PR, a move that failed and left its owed row with
// the error. The pull-requests read model must show that error.
func TestPRAutoComplete_AllMergedShowsRecordedTransitionFailure(t *testing.T) {
	fixtureOwed(t)
	secret := "blocked-recorded"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	const inst int64 = 12800001
	issue := prAutoCompleteTestIssue(t, "blocked auto-complete", inst)
	firePRWebhook(t, secret, inst, 1, "Closes "+issue.Identifier, "", "fix/blocked", "merged")
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='in_progress' WHERE id=$1`, issue.ID); err != nil {
		t.Fatal(err)
	}
	if got := prAutoCompleteStateForTest(t, issue.ID); got.State != prAutoCompleteAllMerged || got.BlockedReason != "" {
		t.Fatalf("nothing recorded yet: want all_merged unblocked, got %+v", got)
	}
	upsertOwed(t, issue.ID)
	boom := errors.New("status entry condition refused the move")
	_ = testHandler.runPRMergeOwed(context.Background(), parseUUID(testWorkspaceID), parseUUID(issue.ID), func(context.Context) error { return boom })
	got := prAutoCompleteStateForTest(t, issue.ID)
	if got.State != prAutoCompleteAllMerged || got.BlockedReason != prAutoCompleteBlockedFailed || !strings.Contains(got.BlockedMessage, "entry condition refused") {
		t.Fatalf("want all_merged blocked by the recorded failure, got %+v", got)
	}
}
