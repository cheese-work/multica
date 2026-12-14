package handler

import (
	"net/http"
	"testing"
)

type decisionRow struct {
	ID, Reason, Step, Selected, Original string
	Revision                             int64
	SelectedNull                         bool
}

func loadDecision(t *testing.T, issueID string) (decisionRow, bool) {
	t.Helper()
	var d decisionRow
	var selected *string
	rows := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE issue_id = $1`, issueID)
	if rows == 0 {
		return d, false
	}
	dbfx.QueryRow(t, `SELECT id::text, reason, step, selected_agent_id::text, original_agent_id::text, handoff_revision
		FROM workflow_dispatch_decision WHERE issue_id = $1 ORDER BY handoff_revision DESC LIMIT 1`, issueID).
		Scan(&d.ID, &d.Reason, &d.Step, &selected, &d.Original, &d.Revision)
	if selected == nil {
		d.SelectedNull = true
	} else {
		d.Selected = *selected
	}
	return d, true
}

func issueRevision(t *testing.T, issueID string) int64 {
	t.Helper()
	var rev int64
	dbfx.QueryRow(t, `SELECT revision FROM issue WHERE id = $1`, issueID).Scan(&rev)
	return rev
}

// The rerouted author's decision, activity, role row and task share one ID, and
// the task context keeps its other keys.
func TestWorkflowFailoverDecisionAuthorRerouteAgreesAcrossTaskActivityRole(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): decision agreement")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	d, ok := loadDecision(t, issueID)
	if !ok {
		t.Fatal("no decision row for a rerouted handoff")
	}
	if d.Reason != "provider_breaker_hold" || d.Step != "in_progress" || d.Selected != c.googleAuthor || d.Original != c.anthropicAuthor {
		t.Fatalf("decision = %+v, want provider_breaker_hold in_progress %s -> %s", d, c.anthropicAuthor, c.googleAuthor)
	}
	if rev := issueRevision(t, issueID); d.Revision != rev {
		t.Fatalf("decision revision %d != committed issue revision %d", d.Revision, rev)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover' AND details->>'dispatch_decision_id' = $2`, issueID, d.ID); n != 1 {
		t.Fatalf("workflow_failover activity rows = %d, want 1", n)
	}
	var taskDecision, taskReason string
	var taskVersion int
	dbfx.QueryRow(t, `SELECT context->'workflow_failover'->>'dispatch_decision_id', context->'workflow_failover'->>'failover_reason', (context->'workflow_failover'->>'version')::int
		FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.googleAuthor).Scan(&taskDecision, &taskReason, &taskVersion)
	if taskDecision != d.ID || taskReason != "provider_breaker_hold" || taskVersion != 1 {
		t.Fatalf("task context = (%s,%s,v%d), want decision %s", taskDecision, taskReason, taskVersion, d.ID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'agent_id' = $2 AND details->>'dispatch_decision_id' = $3`, issueID, c.googleAuthor, d.ID); n != 1 {
		t.Fatalf("workflow_role rows with the decision ID = %d, want 1", n)
	}
	// The handoff payload keeps its string map and adds nothing outside it.
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id <> $2`, issueID, c.googleAuthor); n != 0 {
		t.Fatalf("anonymous or original-agent tasks = %d, want 0", n)
	}
}

// No-start stores assignment and decision with no task.
func TestWorkflowFailoverDecisionNoStartStoresDecisionWithoutTask(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): decision no-start")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress", "suppress_run": true}).Want(http.StatusOK)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != c.googleAuthor {
		t.Fatalf("decision = %+v ok=%v, want selected %s", d, ok, c.googleAuthor)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 0 {
		t.Fatalf("tasks = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover'`, issueID); n != 1 {
		t.Fatalf("workflow_failover activity = %d, want 1", n)
	}
}

// A closed breaker emits no decision, no activity and no context key.
func TestWorkflowFailoverDecisionClosedBreakerLeavesNoTrace(t *testing.T) {
	c := newFailoverAuthorCase(t)
	issueID := todoIssue(t, c, "fix(router): decision closed")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, ok := loadDecision(t, issueID); ok {
		t.Fatal("a closed breaker recorded a decision")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover'`, issueID); n != 0 {
		t.Fatalf("workflow_failover activity = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND context ? 'workflow_failover'`, issueID); n != 0 {
		t.Fatalf("tasks with failover context = %d, want 0", n)
	}
}

// A held work primary with no healthy alternate keeps its waitable assignment
// and records the exhaustion on its decision and task.
func TestWorkflowFailoverDecisionNoHealthyFallbackRetainsPrimary(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := todoIssue(t, c, "fix(router): decision exhausted work")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Reason != "no_healthy_fallback" || d.Selected != c.anthropicAuthor {
		t.Fatalf("decision = %+v ok=%v, want no_healthy_fallback keeping %s", d, ok, c.anthropicAuthor)
	}
	var taskDecision string
	dbfx.QueryRow(t, `SELECT context->'workflow_failover'->>'dispatch_decision_id' FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.anthropicAuthor).Scan(&taskDecision)
	if taskDecision != d.ID {
		t.Fatalf("task decision = %q, want %s", taskDecision, d.ID)
	}
}

// A blocked review stores a decision with no selected identity, the refusal
// code and its candidate scope, and no task.
func TestWorkflowFailoverDecisionBlockedReviewStoresRefusalEvidence(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := c.issue(t, "fix(router): decision blocked", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Reason != "provider_diversity_not_satisfiable" || !d.SelectedNull || d.Step != statusAgentReview {
		t.Fatalf("decision = %+v ok=%v, want blocked review with no selected agent", d, ok)
	}
	var code, scope string
	dbfx.QueryRow(t, `SELECT candidate_evidence->>'refusal_code', candidate_evidence->>'candidate_scope' FROM workflow_dispatch_decision WHERE id = $1`, d.ID).Scan(&code, &scope)
	if code != reasonCodeReviewerPoolExhaustedByBreaker || scope != reviewerCandidateScope {
		t.Fatalf("evidence = (%s,%s), want refusal code and candidate scope", code, scope)
	}
	if n := failoverActiveTasks(t, issueID); n != 0 {
		t.Fatalf("tasks = %d, want 0", n)
	}
	// An unchanged retry adds no decision, activity or task.
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if n := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE issue_id = $1`, issueID); n != 1 {
		t.Fatalf("decisions after unchanged retry = %d, want 1", n)
	}
}

// A rerouted reviewer's task carries the decision.
func TestWorkflowFailoverDecisionReviewerRerouteTaskCarriesDecision(t *testing.T) {
	c := newFailoverReviewCase(t, true, nil)
	seedProviderBreaker(t, "openai", "open")
	issueID := c.issue(t, "fix(router): decision reviewer reroute", c.anthropicAuthor)
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != c.googleRev {
		t.Fatalf("decision = %+v ok=%v, want selected %s", d, ok, c.googleRev)
	}
	var taskDecision string
	dbfx.QueryRow(t, `SELECT context->'workflow_failover'->>'dispatch_decision_id' FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.googleRev).Scan(&taskDecision)
	if taskDecision != d.ID {
		t.Fatalf("task decision = %q, want %s", taskDecision, d.ID)
	}
}
