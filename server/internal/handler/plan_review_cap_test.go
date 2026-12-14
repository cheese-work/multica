package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12321: a plan, design or spec issue gets plan_review.max_rounds CHANGES
// rounds (default 2). At the capped round a finding that is not security,
// data loss or an irreversible contract no longer sends the plan back: the
// verdict takes the step's PASS exit and the findings are recorded as follow-ups.

func planFinding(severity, category string) map[string]any {
	return map[string]any{"severity": severity, "summary": "plan finding " + severity + " " + category, "category": category}
}

// newPlanLoop is the review loop of a plan issue.
func newPlanLoop(t *testing.T) reviewLoop {
	t.Helper()
	l := newReviewLoop(t)
	dbfx.Exec(t, `UPDATE issue SET title = 'plan: cap the loop' WHERE id = $1`, l.issueID)
	return l
}

func (l reviewLoop) wantStatus(t *testing.T, want string) {
	t.Helper()
	if got, _, _ := issueStatusAndAssignee(t, l.issueID); got != want {
		t.Fatalf("issue status = %q, want %q", got, want)
	}
}

func TestPlanReview_FirstChangesRoundStillMovesBack(t *testing.T) {
	l := newPlanLoop(t)
	l.verdict(t, "in_progress", planFinding("P1", "scope_creep")).Want(http.StatusOK)
	l.wantStatus(t, "in_progress")
	if n := l.count(t, "review_passed"); n != 0 {
		t.Fatalf("review_passed rows = %d, want 0", n)
	}
}

// The capped round is an effective PASS: a standing signer for the approval and
// close checks, no blocker in its findings, and the findings handed on as an
// unchecked checklist in the issue thread.
func TestPlanReview_SecondRoundNonCriticalPassesWithFollowUps(t *testing.T) {
	l := newPlanLoop(t)
	l.priorChangesRounds(t, 1, "")
	l.verdict(t, "in_progress", planFinding("P1", "scope_creep"), planFinding("P1", "security")).Want(http.StatusOK)
	l.wantStatus(t, "in_review")
	if n := l.count(t, "review_passed"); n != 1 {
		t.Fatalf("review_passed rows = %d, want 1", n)
	}
	if n := l.count(t, "review_changes_requested"); n != 1 {
		t.Fatalf("recorded CHANGES rounds = %d, want only the earlier one", n)
	}
	var findings, deferred string
	dbfx.QueryRow(t, `SELECT details->>'findings', details->>'deferred_findings' FROM activity_log WHERE issue_id = $1 AND action = 'review_passed'`, l.issueID).Scan(&findings, &deferred)
	if findings != "[]" || !strings.Contains(deferred, "scope_creep") || !strings.Contains(deferred, "security") {
		t.Fatalf("PASS row: findings %q, deferred %q", findings, deferred)
	}
	signer, err := recordedPassSigner(t.Context(), testHandler.Queries, parseUUID(l.issueID))
	if err != nil || !signer.Valid || uuidToString(signer) != l.agentID {
		t.Fatalf("recordedPassSigner = %v, %v; want the reviewer %s", signer, err, l.agentID)
	}
	var comment string
	dbfx.QueryRow(t, `SELECT content FROM comment WHERE issue_id = $1 AND content LIKE '%- [ ] %' ORDER BY created_at DESC LIMIT 1`, l.issueID).Scan(&comment)
	if !strings.Contains(comment, "- [ ] [P1] scope_creep:") || !strings.Contains(comment, "- [ ] [P1] security:") {
		t.Fatalf("follow-up checklist comment = %q", comment)
	}
}

func TestPlanReview_SecondRoundCriticalStillStopsForAPerson(t *testing.T) {
	for _, category := range []string{"security", "data_loss", "irreversible_contract", ""} {
		t.Run("P0 "+category, func(t *testing.T) {
			l := newPlanLoop(t)
			l.priorChangesRounds(t, 1, "")
			l.verdict(t, "in_progress", planFinding("P1", "scope_creep"), planFinding("P0", category)).Want(http.StatusOK)
			l.wantStatus(t, "need_decision")
			if n := l.count(t, "review_passed"); n != 0 {
				t.Fatalf("review_passed rows = %d, want 0", n)
			}
		})
	}
}

// Each fixture inserts the shared workspace's review statuses, so the two cases
// run as subtests: the first fixture cleans up before the second is built.
func TestPlanReview_ConfiguredCapMovesTheCappedRound(t *testing.T) {
	setWorkspaceSettings(t, `{"plan_review":{"max_rounds":3}}`)
	t.Run("below the cap", func(t *testing.T) {
		l := newPlanLoop(t)
		l.priorChangesRounds(t, 1, "")
		l.verdict(t, "in_progress", planFinding("P1", "scope_creep")).Want(http.StatusOK)
		l.wantStatus(t, "in_progress")
	})
	t.Run("at the cap", func(t *testing.T) {
		l := newPlanLoop(t)
		l.priorChangesRounds(t, 2, "")
		l.verdict(t, "in_progress", planFinding("P1", "scope_creep")).Want(http.StatusOK)
		l.wantStatus(t, "in_review")
	})
}

func TestPlanReview_CodeIssueKeepsTheThreeRoundCap(t *testing.T) {
	l := newReviewLoop(t) // title "review loop": not a plan
	l.priorChangesRounds(t, 1, "")
	l.verdict(t, "in_progress", planFinding("P1", "scope_creep")).Want(http.StatusOK)
	l.wantStatus(t, "in_progress")
	if n := l.count(t, "review_passed"); n != 0 {
		t.Fatalf("review_passed rows = %d, want 0", n)
	}
}

func TestPlanReview_EntryAfterTheCapGoesToNeedDecision(t *testing.T) {
	c := newRoundCap(t)
	dbfx.Exec(t, `UPDATE issue SET title = 'spec: cap the loop' WHERE id = $1`, c.issueID)
	c.changesRound(t, 200)
	c.changesRound(t, 100)
	c.enterReview(t)
	if got := c.status(t); got != "need_decision" {
		t.Fatalf("status after the 2nd round of a plan = %q, want need_decision", got)
	}
}

// A settings write refuses a plan_review value that would loosen or break the cap.
func TestUpdateWorkspaceValidatesPlanReviewSetting(t *testing.T) {
	wsID := pauseWorkspaceFixture(t, "plan-review-save")
	save := func(value any) *testutil.Response {
		req := withURLParam(newRequest("PATCH", "/api/workspaces/"+wsID, map[string]any{"settings": map[string]any{"plan_review": value}}), "id", wsID)
		return testutil.Call(t, testHandler.UpdateWorkspace, req)
	}
	res := save(map[string]any{"max_rounds": 0}).Want(http.StatusBadRequest)
	if !strings.Contains(res.Text(), "plan_review") {
		t.Errorf("400 body does not name the key: %s", res.Text())
	}
	save(map[string]any{"max_rounds": 9}).Want(http.StatusBadRequest)
	save("two").Want(http.StatusBadRequest)
	save(map[string]any{"max_rounds": 2}).Want(http.StatusOK)
}
