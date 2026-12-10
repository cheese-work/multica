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
	if n := l.count(t, "review_followups_recorded"); n != 0 {
		t.Fatalf("follow-up rows = %d, want 0", n)
	}
}

func TestPlanReview_SecondRoundNonCriticalPassesWithFollowUps(t *testing.T) {
	l := newPlanLoop(t)
	l.priorChangesRounds(t, 1, "")
	l.verdict(t, "in_progress", planFinding("P1", "scope_creep"), planFinding("P0", "missing_test_first")).Want(http.StatusOK)
	l.wantStatus(t, "in_review")
	if n := l.count(t, "review_followups_recorded"); n != 1 {
		t.Fatalf("follow-up rows = %d, want 1", n)
	}
	if n := l.count(t, "review_changes_requested"); n != 2 {
		t.Fatalf("recorded rounds = %d, want 2", n)
	}
	var details string
	dbfx.QueryRow(t, `SELECT details::text FROM activity_log WHERE issue_id = $1 AND action = 'review_followups_recorded'`, l.issueID).Scan(&details)
	if details == "" || !strings.Contains(details, "scope_creep") {
		t.Fatalf("follow-up details %q lack the findings", details)
	}
}

func TestPlanReview_SecondRoundCriticalStillStopsForAPerson(t *testing.T) {
	for _, category := range []string{"security", "data_loss", "irreversible_contract"} {
		t.Run(category, func(t *testing.T) {
			l := newPlanLoop(t)
			l.priorChangesRounds(t, 1, "")
			l.verdict(t, "in_progress", planFinding("P1", "scope_creep"), planFinding("P0", category)).Want(http.StatusOK)
			l.wantStatus(t, "need_decision")
			if n := l.count(t, "review_followups_recorded"); n != 0 {
				t.Fatalf("follow-up rows = %d, want 0", n)
			}
		})
	}
}

func TestPlanReview_ConfiguredCapMovesTheCappedRound(t *testing.T) {
	setWorkspaceSettings(t, `{"plan_review":{"max_rounds":3}}`)
	l := newPlanLoop(t)
	l.priorChangesRounds(t, 1, "")
	l.verdict(t, "in_progress", planFinding("P1", "scope_creep")).Want(http.StatusOK)
	l.wantStatus(t, "in_progress")

	l2 := newPlanLoop(t)
	l2.priorChangesRounds(t, 2, "")
	l2.verdict(t, "in_progress", planFinding("P1", "scope_creep")).Want(http.StatusOK)
	l2.wantStatus(t, "in_review")
}

func TestPlanReview_CodeIssueKeepsTheThreeRoundCap(t *testing.T) {
	l := newReviewLoop(t) // title "review loop": not a plan
	l.priorChangesRounds(t, 1, "")
	l.verdict(t, "in_progress", planFinding("P1", "scope_creep")).Want(http.StatusOK)
	l.wantStatus(t, "in_progress")
	if n := l.count(t, "review_followups_recorded"); n != 0 {
		t.Fatalf("follow-up rows = %d, want 0", n)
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
