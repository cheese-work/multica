package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-13181 (leader-cut W2a): `status blocked --reason-code <code>` is a
// validated enum stored on the issue and an activity row, and routes the move
// deterministically without a Leader run.

func TestBlockedReasonRoute_Table(t *testing.T) {
	all := blockedReasonFacts{HasBlockedOn: true, NeedDecisionAvailable: true, CancelledAvailable: true, AgentReviewAvailable: true, ReviewerFound: true}
	for _, tc := range []struct {
		name  string
		code  string
		facts blockedReasonFacts
		want  blockedReasonRoute
	}{
		{"human goes to need_decision without a run", "human", all, blockedReasonRoute{Status: "need_decision", SuppressRun: true}},
		{"access goes to need_decision without a run", "access", all, blockedReasonRoute{Status: "need_decision", SuppressRun: true}},
		{"human stays blocked when the workflow has no need_decision", "human", blockedReasonFacts{}, blockedReasonRoute{}},
		{"access stays blocked when the workflow has no need_decision", "access", blockedReasonFacts{}, blockedReasonRoute{}},
		{"dependency with a ref stays blocked", "dependency", all, blockedReasonRoute{}},
		{"dependency without a ref is refused", "dependency", blockedReasonFacts{}, blockedReasonRoute{Refusal: blockedReasonDependencyRefusal}},
		{"review_gate with a reviewer goes to agent_review", "review_gate", all, blockedReasonRoute{Status: "agent_review", PickReviewer: true}},
		{"review_gate without a reviewer opens need_decision", "review_gate", blockedReasonFacts{NeedDecisionAvailable: true, AgentReviewAvailable: true}, blockedReasonRoute{Status: "need_decision", SuppressRun: true, Note: reviewGateDiversityNotSatisfiable}},
		{"review_gate without agent_review opens need_decision", "review_gate", blockedReasonFacts{NeedDecisionAvailable: true, ReviewerFound: true}, blockedReasonRoute{Status: "need_decision", SuppressRun: true, Note: reviewGateDiversityNotSatisfiable}},
		{"review_gate with nowhere to go stays blocked", "review_gate", blockedReasonFacts{}, blockedReasonRoute{}},
		{"obsolete closes", "obsolete", all, blockedReasonRoute{Status: "cancelled", SuppressRun: true}},
		{"obsolete stays blocked without cancelled", "obsolete", blockedReasonFacts{}, blockedReasonRoute{}},
		{"host has no route yet", "host", all, blockedReasonRoute{}},
		{"other has no route", "other", all, blockedReasonRoute{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := routeBlockedReason(tc.code, tc.facts); got != tc.want {
				t.Fatalf("route = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func reasonMetadata(t *testing.T, issueID string) (string, bool) {
	t.Helper()
	var v *string
	dbfx.QueryRow(t, `SELECT metadata ->> 'blocked_reason_code' FROM issue WHERE id = $1`, issueID).Scan(&v)
	if v == nil {
		return "", false
	}
	return *v, true
}

func reasonMove(t *testing.T, issueID string, body map[string]any) *testutil.Response {
	t.Helper()
	return updateIssueForTest(t, issueID, body)
}

func TestBlockedReasonCode_Validation(t *testing.T) {
	seedTestCatalog(t)
	issue := dbfx.Issue(t, "reason-validation", testutil.Cols{"status": "in_progress"})
	reasonMove(t, issue, map[string]any{"status": "blocked", "reason_code": "nonsense", "suppress_run": true}).Want(http.StatusBadRequest)
	reasonMove(t, issue, map[string]any{"status": "blocked", "reason_code": "", "suppress_run": true}).Want(http.StatusBadRequest)
	reasonMove(t, issue, map[string]any{"status": "in_review", "reason_code": "other", "suppress_run": true}).Want(http.StatusBadRequest)
	reasonMove(t, issue, map[string]any{"reason_code": "other", "suppress_run": true}).Want(http.StatusBadRequest)
	resp := reasonMove(t, issue, map[string]any{"status": "blocked", "reason_code": "bogus", "suppress_run": true}).Want(http.StatusBadRequest)
	for _, code := range blockedReasonCodes {
		if !strings.Contains(resp.Body.String(), code) {
			t.Fatalf("error %q does not list %q", resp.Body.String(), code)
		}
	}
	if status, _, _ := issueStatusAndAssignee(t, issue); status != "in_progress" {
		t.Fatalf("a refused write moved the issue to %q", status)
	}
	if _, ok := reasonMetadata(t, issue); ok {
		t.Fatal("a refused write must not store blocked_reason_code")
	}
}

// Every reason code, written through the real UpdateIssue path.
func TestBlockedReasonCode_TableThroughUpdateIssue(t *testing.T) {
	seedTestCatalog(t)
	createTestCustomStatus(t, "need_decision", "started")
	for _, tc := range []struct {
		code       string
		blockedOn  string
		wantStatus string
		wantStored bool
		wantRun    bool
	}{
		{"human", "", "need_decision", false, false},
		{"access", "", "need_decision", false, false},
		{"dependency", "pr:merged", "blocked", true, false},
		{"host", "", "blocked", true, false},
		{"obsolete", "", "cancelled", false, false},
		{"other", "", "blocked", true, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			issue := dbfx.Issue(t, "reason-"+tc.code, testutil.Cols{"status": "in_progress"})
			body := map[string]any{"status": "blocked", "reason_code": tc.code, "suppress_run": true}
			if tc.blockedOn != "" {
				body["blocked_on"] = tc.blockedOn
			}
			reasonMove(t, issue, body).Want(http.StatusOK)
			if status, _, _ := issueStatusAndAssignee(t, issue); status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", status, tc.wantStatus)
			}
			got, stored := reasonMetadata(t, issue)
			if stored != tc.wantStored || (stored && got != tc.code) {
				t.Fatalf("metadata.blocked_reason_code = %q (set %v), want stored=%v", got, stored, tc.wantStored)
			}
			// Every route leaves the code on an activity row.
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'blocked_reason_recorded' AND details->>'reason_code' = $2 AND details->>'to' = $3`, issue, tc.code, tc.wantStatus); n != 1 {
				t.Fatalf("blocked_reason_recorded rows = %d, want 1", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched')`, issue); n != 0 {
				t.Fatalf("runs = %d, want 0", n)
			}
		})
	}
}

func TestBlockedReasonCode_DependencyRequiresABlockedOnRef(t *testing.T) {
	seedTestCatalog(t)
	issue := dbfx.Issue(t, "reason-dependency-bare", testutil.Cols{"status": "in_progress"})
	resp := reasonMove(t, issue, map[string]any{"status": "blocked", "reason_code": "dependency", "suppress_run": true}).Want(http.StatusBadRequest)
	if !strings.Contains(resp.Body.String(), "blocked_on") {
		t.Fatalf("error %q does not name blocked_on", resp.Body.String())
	}
	if status, _, _ := issueStatusAndAssignee(t, issue); status != "in_progress" {
		t.Fatalf("a refused write moved the issue to %q", status)
	}
}

func TestBlockedReasonCode_ClearedWhenTheIssueLeavesOrReentersBlocked(t *testing.T) {
	seedTestCatalog(t)
	issue := dbfx.Issue(t, "reason-cleared", testutil.Cols{"status": "in_progress"})
	reasonMove(t, issue, map[string]any{"status": "blocked", "reason_code": "other", "suppress_run": true}).Want(http.StatusOK)
	reasonMove(t, issue, map[string]any{"status": "in_progress", "suppress_run": true}).Want(http.StatusOK)
	if got, ok := reasonMetadata(t, issue); ok {
		t.Fatalf("blocked_reason_code = %q after leaving blocked, want cleared", got)
	}
	reasonMove(t, issue, map[string]any{"status": "blocked", "reason_code": "host", "suppress_run": true}).Want(http.StatusOK)
	reasonMove(t, issue, map[string]any{"status": "in_progress", "suppress_run": true}).Want(http.StatusOK)
	reasonMove(t, issue, map[string]any{"status": "blocked", "suppress_run": true}).Want(http.StatusOK)
	if got, ok := reasonMetadata(t, issue); ok {
		t.Fatalf("a blocked move without a code kept a stale blocked_reason_code %q", got)
	}
}

// Moves without a code behave exactly as before.
func TestBlockedWithoutReasonCodeBehavesAsBefore(t *testing.T) {
	seedTestCatalog(t)
	issue := dbfx.Issue(t, "reason-none", testutil.Cols{"status": "in_progress"})
	reasonMove(t, issue, map[string]any{"status": "blocked", "suppress_run": true}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issue); status != "blocked" {
		t.Fatalf("status = %q, want blocked", status)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'blocked_reason_recorded'`, issue); n != 0 {
		t.Fatalf("blocked_reason_recorded rows = %d, want 0", n)
	}
}

// reviewGateCase is a reviewer case whose workflow also lists agent_review and
// need_decision.
func reviewGateCase(t *testing.T, author string, reviewers ...string) reviewerCase {
	t.Helper()
	c := newReviewerCase(t, author, reviewers...)
	createTestCustomStatus(t, "need_decision", "started")
	createTestCustomStatus(t, statusAgentReview, "started")
	setColumnHandoff(t, c.projectID, statusAgentReview, map[string]any{
		"handler": map[string]any{"type": "reviewer"}, "instructions": "Review the PR.",
	}).Want(http.StatusOK)
	setColumnHandoff(t, c.projectID, "need_decision", handToAgent(author, "Decide.")).Want(http.StatusOK)
	return c
}

// review_gate: the reviewer comes from labs absent across every head-commit
// author, and the move lands on agent_review assigned to that reviewer.
func TestBlockedReasonCode_ReviewGateRepicksReviewer(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openai := reviewerAgent(t, "codex", "gpt-5.5")
	c := reviewGateCase(t, author, sameLab, openai)
	issueID := c.issue(t, author)

	reasonMove(t, issueID, map[string]any{"status": "blocked", "reason_code": "review_gate", "suppress_run": true}).Want(http.StatusOK)

	if status, typ, id := issueStatusAndAssignee(t, issueID); status != "agent_review" || typ != "agent" || id != openai {
		t.Fatalf("issue = (%s, %s, %s), want agent_review assigned to the other-lab reviewer %s", status, typ, id, openai)
	}
}

func TestBlockedReasonCode_ReviewGateWithNoIndependentReviewerOpensNeedDecision(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	sameLab := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := reviewGateCase(t, author, sameLab)
	issueID := c.issue(t, author)

	// No suppress_run: the route itself must start no run at the author's
	// need_decision step.
	reasonMove(t, issueID, map[string]any{"status": "blocked", "reason_code": "review_gate"}).Want(http.StatusOK)

	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "need_decision" {
		t.Fatalf("status = %q, want need_decision", status)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched')`, issueID); n != 0 {
		t.Fatalf("runs = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'blocked_reason_recorded' AND details->>'note' LIKE '%' || $2 || '%'`, issueID, reviewGateDiversityNotSatisfiable); n != 1 {
		t.Fatalf("diversity note rows = %d, want 1", n)
	}
}

// Loop-breaker and dependency link: the dispatch the move to blocked makes.

func reasonEntry(t *testing.T, b blockedSkip, code string) bool {
	t.Helper()
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata || jsonb_build_object('blocked_reason_code', $2::text) WHERE id = $1`, b.issue, code)
	return b.enter(t)
}

func TestBlockedReasonLoopBreaker_SecondIdenticalCodeWithin24hStartsNoRun(t *testing.T) {
	for _, code := range []string{"other", "host", "dependency"} {
		t.Run(code, func(t *testing.T) {
			b := newBlockedSkip(t, "")
			if !reasonEntry(t, b, code) || b.runs(t) != 1 {
				t.Fatalf("the first entry must start its run (pending runs = %d)", b.runs(t))
			}
			dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, b.issue)
			if reasonEntry(t, b, code) {
				t.Fatal("the second identical code within 24h started a run")
			}
			if got := b.runs(t); got != 0 {
				t.Fatalf("pending runs = %d, want 0", got)
			}
			if got := b.acts(t, "blocked_reason_loop_breaker"); got != 1 {
				t.Fatalf("blocked_reason_loop_breaker rows = %d, want 1", got)
			}
		})
	}
}

func TestBlockedReasonLoopBreaker_KeysOnIssueCodeAndWindow(t *testing.T) {
	b := newBlockedSkip(t, "")
	if !reasonEntry(t, b, "other") {
		t.Fatal("first run must start")
	}
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, b.issue)

	// A different code on the same issue is a different episode.
	if !reasonEntry(t, b, "host") {
		t.Fatal("a different code must start its own run")
	}
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, b.issue)

	// The same code on another issue is independent.
	other := newBlockedSkip(t, "")
	if !reasonEntry(t, other, "other") {
		t.Fatal("the same code on another issue must start its run")
	}

	// A run older than 24h no longer counts.
	dbfx.Exec(t, `UPDATE activity_log SET created_at = now() - interval '25 hours' WHERE issue_id = $1 AND action = 'blocked_reason_run:other'`, b.issue)
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, b.issue)
	if !reasonEntry(t, b, "other") {
		t.Fatal("a recovery run older than 24h must not block the next one")
	}
}

func TestBlockedReasonLoopBreaker_NoCodeKeepsTheEntryRun(t *testing.T) {
	b := newBlockedSkip(t, "")
	for i := 0; i < 2; i++ {
		dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, b.issue)
		if !b.enter(t) {
			t.Fatalf("entry %d without a code must start its run", i+1)
		}
	}
}

// dependency: the owner's live wakeup on the ref links the entry whatever the
// blocked_run_skip mode says, so no run starts.
func TestBlockedReasonDependency_LinksTheOwnersWakeupInAnyMode(t *testing.T) {
	for _, mode := range []string{"", "warn", "block"} {
		t.Run("mode="+mode, func(t *testing.T) {
			b := newBlockedSkip(t, mode)
			b.linked(t, "")
			if reasonEntry(t, b, "dependency") {
				t.Fatal("a dependency entry with a live wakeup started a run")
			}
			if b.runs(t) != 0 || b.acts(t, "blocked_entry_linked") != 1 {
				t.Fatalf("runs = %d, linked rows = %d, want 0 and 1", b.runs(t), b.acts(t, "blocked_entry_linked"))
			}
		})
	}
}

// Without a live wakeup the entry falls back to today's run, once: nothing is
// stranded, and the loop-breaker caps the repeat.
func TestBlockedReasonDependency_WithoutAWakeupRunsOnceAndSaysSo(t *testing.T) {
	b := newBlockedSkip(t, "")
	if !reasonEntry(t, b, "dependency") {
		t.Fatal("an unbound dependency must keep the entry run")
	}
	if got := b.acts(t, "blocked_reason_dependency_unbound"); got != 1 {
		t.Fatalf("blocked_reason_dependency_unbound rows = %d, want 1", got)
	}
}
