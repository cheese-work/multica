package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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

func taskDecisionID(t *testing.T, issueID, agentID string) string {
	t.Helper()
	var id *string
	dbfx.QueryRow(t, `SELECT context->'workflow_failover'->>'dispatch_decision_id' FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`, issueID, agentID).Scan(&id)
	if id == nil {
		return ""
	}
	return *id
}

// Create resolves the final agent through the selector on its own transaction
// and commits issue, decision and activity together; the post-commit task reads
// the committed decision.
func TestWorkflowFailoverDecisionCreateReroutesAndCommitsDecision(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issue := createIssueForTest(t, map[string]any{"title": "fix(router): create reroute " + workflowTestSuffix(), "project_id": c.projectID, "status": "in_progress"})
	if issue.AssigneeID == nil || *issue.AssigneeID != c.googleAuthor {
		t.Fatalf("assignee = %v, want rerouted google author %s", issue.AssigneeID, c.googleAuthor)
	}
	d, ok := loadDecision(t, issue.ID)
	if !ok || d.Reason != "provider_breaker_hold" || d.Selected != c.googleAuthor || d.Original != c.anthropicAuthor {
		t.Fatalf("decision = %+v ok=%v, want provider_breaker_hold %s -> %s", d, ok, c.anthropicAuthor, c.googleAuthor)
	}
	if rev := issueRevision(t, issue.ID); d.Revision != rev {
		t.Fatalf("decision revision %d != committed revision %d", d.Revision, rev)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover' AND details->>'dispatch_decision_id' = $2`, issue.ID, d.ID); n != 1 {
		t.Fatalf("workflow_failover activity = %d, want 1", n)
	}
	if got := taskDecisionID(t, issue.ID, c.googleAuthor); got != d.ID {
		t.Fatalf("task decision = %q, want %s", got, d.ID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'dispatch_decision_id' = $2`, issue.ID, d.ID); n != 1 {
		t.Fatalf("role rows with decision = %d, want 1", n)
	}
}

// A closed breaker on create changes nothing.
func TestWorkflowFailoverDecisionCreateClosedBreakerBaseline(t *testing.T) {
	c := newFailoverAuthorCase(t)
	issue := createIssueForTest(t, map[string]any{"title": "fix(router): create closed " + workflowTestSuffix(), "project_id": c.projectID, "status": "in_progress"})
	if issue.AssigneeID == nil || *issue.AssigneeID != c.anthropicAuthor {
		t.Fatalf("assignee = %v, want baseline %s", issue.AssigneeID, c.anthropicAuthor)
	}
	if _, ok := loadDecision(t, issue.ID); ok {
		t.Fatal("closed breaker create recorded a decision")
	}
}

// A process interruption between the create commit and the enqueue needs no
// request-local state: a later enqueue reads the committed decision.
func TestWorkflowFailoverDecisionSurvivesInterruptionAfterCreateCommit(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issue := createIssueForTest(t, map[string]any{"title": "fix(router): create interrupted " + workflowTestSuffix(), "project_id": c.projectID, "status": "in_progress"})
	d, ok := loadDecision(t, issue.ID)
	if !ok {
		t.Fatal("no decision after create commit")
	}
	// The process died before the enqueue: no task exists.
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issue.ID)
	current, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issue.ID))
	if err != nil {
		t.Fatalf("load issue: %v", err)
	}
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(context.Background(), current); err != nil {
		t.Fatalf("late enqueue: %v", err)
	}
	if got := taskDecisionID(t, issue.ID, c.googleAuthor); got != d.ID {
		t.Fatalf("late task decision = %q, want %s", got, d.ID)
	}
}

// A decision is never borrowed by a different revision or agent.
func TestWorkflowFailoverDecisionNotReusedForWrongRevisionOrAgent(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issue := createIssueForTest(t, map[string]any{"title": "fix(router): wrong revision " + workflowTestSuffix(), "project_id": c.projectID, "status": "in_progress"})
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issue.ID)
	// Another write moves the issue to a new revision before the enqueue.
	dbfx.Exec(t, `UPDATE issue SET revision = revision + 1 WHERE id = $1`, issue.ID)
	current, _ := testHandler.Queries.GetIssue(context.Background(), parseUUID(issue.ID))
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(context.Background(), current); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if got := taskDecisionID(t, issue.ID, c.googleAuthor); got != "" {
		t.Fatalf("task at a later revision borrowed decision %q", got)
	}
	// Right revision, different agent: the decision selected google, not openai.
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issue.ID)
	dbfx.Exec(t, `UPDATE workflow_dispatch_decision SET handoff_revision = (SELECT revision FROM issue WHERE id = $1) WHERE issue_id = $1`, issue.ID)
	dbfx.Exec(t, `UPDATE issue SET assignee_id = $2 WHERE id = $1`, issue.ID, c.openaiAuthor)
	current, _ = testHandler.Queries.GetIssue(context.Background(), parseUUID(issue.ID))
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(context.Background(), current); err != nil {
		t.Fatalf("enqueue other agent: %v", err)
	}
	if got := taskDecisionID(t, issue.ID, c.openaiAuthor); got != "" {
		t.Fatalf("task of another agent borrowed decision %q", got)
	}
}

// Deferred create (channel media) inserts its inert task with the decision.
func TestWorkflowFailoverDecisionDeferredCreateCarriesDecision(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	req := newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, nil)
	wsUUID := parseUUID(testWorkspaceID)
	res, err := testHandler.IssueService.Create(context.Background(), service.IssueCreateParams{
		WorkspaceID:     wsUUID,
		HandoffResolver: testHandler.createHandoffResolver(req, testWorkspaceID, "member", parseUUID(testUserID), parseUUID(testUserID), pgtype.UUID{}, "fix(router): deferred"),
		Title:           "fix(router): deferred " + workflowTestSuffix(),
		Status:          "in_progress",
		Priority:        "none",
		CreatorType:     "member",
		CreatorID:       parseUUID(testUserID),
		ProjectID:       parseUUID(c.projectID),
	}, service.IssueCreateOpts{AssignedAgentRunFireAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	issueID := util.UUIDToString(res.Issue.ID)
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM issue WHERE id = $1`, issueID) })
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != c.googleAuthor {
		t.Fatalf("decision = %+v ok=%v, want selected %s", d, ok, c.googleAuthor)
	}
	var status string
	dbfx.QueryRow(t, `SELECT status FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.googleAuthor).Scan(&status)
	if status != "deferred" {
		t.Fatalf("deferred task status = %q", status)
	}
	if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
		t.Fatalf("deferred task decision = %q, want %s", got, d.ID)
	}
	var channelPending bool
	dbfx.QueryRow(t, `SELECT (context->>'channel_issue_media_pending')::bool FROM agent_task_queue WHERE issue_id = $1`, issueID).Scan(&channelPending)
	if !channelPending {
		t.Fatal("deferred task lost channel_issue_media_pending when failover context was merged")
	}
}

// The batch path commits the same decision and attribution as a single update.
func TestWorkflowFailoverDecisionBatchUpdateCommitsDecision(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	dbfx.Exec(t, `UPDATE agent SET owner_id = $2 WHERE id = $1`, c.googleAuthor, testUserID)
	issueID := todoIssue(t, c, "fix(router): decision batch")
	batchMoveInProgress(t, issueID)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != c.googleAuthor {
		t.Fatalf("decision = %+v ok=%v, want selected %s", d, ok, c.googleAuthor)
	}
	if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
		t.Fatalf("batch task decision = %q, want %s", got, d.ID)
	}
}

// The workflow-edge producer writes decision, activity and run in the caller's
// transaction, and a rollback takes all of them back.
func TestWorkflowFailoverDecisionEdgeMoveCommitsAndRollsBackAtomically(t *testing.T) {
	c := newFailoverAuthorCase(t)
	setColumnHandoff(t, c.projectID, "in_review", handToAgent(c.anthropicAuthor, "Review it.")).Want(http.StatusOK)
	seedProviderBreaker(t, "anthropic", "open")
	ctx := context.Background()

	run := func(commit bool) string {
		issueID := dbfx.Issue(t, "fix(router): decision edge "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "in_progress"})
		issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := testHandler.TxStarter.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		move, err := testHandler.moveIssueOnEdgeTx(ctx, testHandler.Queries.WithTx(tx), issue, "in_review", "ci_green_advance", nil, true, nil)
		if err != nil {
			t.Fatalf("moveIssueOnEdgeTx: %v", err)
		}
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			move.AfterCommit(ctx)
		} else if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		return issueID
	}

	rolled := run(false)
	if _, ok := loadDecision(t, rolled); ok {
		t.Fatal("a rolled-back edge move left a decision")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover'`, rolled); n != 0 {
		t.Fatalf("rolled-back activity = %d", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, rolled); n != 0 {
		t.Fatalf("rolled-back tasks = %d", n)
	}

	committed := run(true)
	d, ok := loadDecision(t, committed)
	if !ok || d.Selected != c.googleAuthor || d.Step != "in_review" {
		t.Fatalf("edge decision = %+v ok=%v, want in_review -> %s", d, ok, c.googleAuthor)
	}
	if got := taskDecisionID(t, committed, c.googleAuthor); got != d.ID {
		t.Fatalf("edge task decision = %q, want %s", got, d.ID)
	}
}

// A failure while persisting the decision rolls the whole write back: no
// assignment, no task, no activity, and no anonymous alternate.
func TestWorkflowFailoverDecisionPersistenceFailureRollsBackWrite(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	dbfx.Exec(t, `CREATE OR REPLACE FUNCTION workflow_dispatch_decision_inject_failure() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected decision failure'; END $$ LANGUAGE plpgsql`)
	dbfx.Exec(t, `CREATE TRIGGER workflow_dispatch_decision_inject BEFORE INSERT ON workflow_dispatch_decision FOR EACH ROW EXECUTE FUNCTION workflow_dispatch_decision_inject_failure()`)
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		dbfx.Exec(t, `DROP TRIGGER IF EXISTS workflow_dispatch_decision_inject ON workflow_dispatch_decision`)
		dbfx.Exec(t, `DROP FUNCTION IF EXISTS workflow_dispatch_decision_inject_failure()`)
	}
	t.Cleanup(drop)

	issueID := todoIssue(t, c, "fix(router): decision rollback")
	before := issueRevision(t, issueID)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusInternalServerError)
	drop()
	if st, _, id := issueStatusAndAssignee(t, issueID); st != "todo" || id == c.googleAuthor {
		t.Fatalf("state after failed persist = (%s,%s), want unchanged todo", st, id)
	}
	if after := issueRevision(t, issueID); after != before {
		t.Fatalf("revision %d -> %d, want rolled back", before, after)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 0 {
		t.Fatalf("tasks = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action IN ('workflow_failover', 'workflow_role')`, issueID); n != 0 {
		t.Fatalf("failover/role activity = %d, want 0", n)
	}
	// The same move succeeds once the failure is gone: nothing was left half done.
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if d, ok := loadDecision(t, issueID); !ok || d.Selected != c.googleAuthor {
		t.Fatalf("retry decision = %+v ok=%v", d, ok)
	}
}

// A pending run that already holds the (issue, agent) slot keeps its own
// attribution: the new decision never overwrites it. The held primary is also
// the issue's live executor and has no healthy alternate, so the work keeps its
// assignment (no_healthy_fallback) and the enqueue coalesces onto the old run.
func TestWorkflowFailoverDecisionDuplicatePendingTaskKeepsItsAttribution(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := todoIssue(t, c, "fix(router): decision dedup")
	dbfx.Task(t, c.anthropicAuthor, testutil.Cols{"issue_id": issueID, "runtime_id": agentRuntime(t, c.anthropicAuthor), "status": "queued"})
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Reason != "no_healthy_fallback" || d.Selected != c.anthropicAuthor {
		t.Fatalf("decision = %+v ok=%v, want no_healthy_fallback keeping %s", d, ok, c.anthropicAuthor)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status IN ('queued','dispatched','running')`, issueID, c.anthropicAuthor); n != 1 {
		t.Fatalf("pending tasks = %d, want the single pre-existing one", n)
	}
	if got := taskDecisionID(t, issueID, c.anthropicAuthor); got != "" {
		t.Fatalf("pre-existing task was re-attributed to decision %q", got)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover' AND details->>'deduplicated' = 'true' AND details->>'dispatch_decision_id' = $2`, issueID, d.ID); n != 1 {
		t.Fatalf("activity reporting deduplication = %d, want 1", n)
	}
}

// Concurrent identical handoffs on one issue: the issue lock serializes them,
// so exactly one commits the rerouted handoff, one decision exists for it, and
// one task is queued for the selected agent carrying that decision. The losers
// never write a second decision, task or activity, and none fails with a 5xx.
func TestWorkflowFailoverDecisionConcurrentHandoffsCommitOneAttributedTask(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): decision race")

	const writers = 8
	codes := make([]int, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			req := withURLParam(newRequest("PUT", "/api/issues/"+issueID, map[string]any{"status": "in_progress"}), "id", issueID)
			testHandler.UpdateIssue(w, req)
			codes[i] = w.Code
		}(i)
	}
	close(start)
	wg.Wait()

	ok := 0
	for i, code := range codes {
		switch {
		case code == http.StatusOK:
			ok++
		case code == http.StatusConflict:
		default:
			t.Fatalf("writer %d got %d, want 200 or 409 (never a 5xx)", i, code)
		}
	}
	if ok == 0 {
		t.Fatalf("no writer committed: %v", codes)
	}
	if st, _, id := issueStatusAndAssignee(t, issueID); st != "in_progress" || id != c.googleAuthor {
		t.Fatalf("state = (%s,%s), want in_progress with %s", st, id, c.googleAuthor)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE issue_id = $1`, issueID); n != 1 {
		t.Fatalf("decisions = %d, want exactly 1 for the one committed handoff", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover'`, issueID); n != 1 {
		t.Fatalf("workflow_failover activity = %d, want 1", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 1 {
		t.Fatalf("tasks = %d, want 1 (no duplicate or alternate task)", n)
	}
	d, _ := loadDecision(t, issueID)
	if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
		t.Fatalf("task decision = %q, want %s", got, d.ID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'dispatch_decision_id' = $2`, issueID, d.ID); n != 1 {
		t.Fatalf("role rows with the decision = %d, want 1", n)
	}
}

// Concurrent handoffs of different issues through one route never share or
// cross-attribute decisions.
func TestWorkflowFailoverDecisionConcurrentIssuesKeepOwnDecisions(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	const issues = 6
	ids := make([]string, issues)
	for i := range ids {
		ids[i] = todoIssue(t, c, "fix(router): decision isolation")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, issues)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			testHandler.UpdateIssue(w, withURLParam(newRequest("PUT", "/api/issues/"+ids[i], map[string]any{"status": "in_progress"}), "id", ids[i]))
			codes[i] = w.Code
		}(i)
	}
	close(start)
	wg.Wait()
	for i, id := range ids {
		if codes[i] != http.StatusOK {
			t.Fatalf("issue %d: %d", i, codes[i])
		}
		d, ok := loadDecision(t, id)
		if !ok || taskDecisionID(t, id, c.googleAuthor) != d.ID {
			t.Fatalf("issue %d decision %+v ok=%v does not match its own task", i, d, ok)
		}
	}
}

// A breaker that closes between the decision and the locked write refuses the
// whole write: nothing is persisted, and the same move then decides afresh.
func TestWorkflowFailoverDecisionStaleSelectionRefusedWritesNothing(t *testing.T) {
	c := newFailoverAuthorCase(t)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): decision stale write")
	ctx := context.Background()
	prev, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	params := db.UpdateIssueParams{
		ID: prev.ID, ProjectID: prev.ProjectID,
		Title:         pgtype.Text{String: prev.Title, Valid: true},
		Description:   prev.Description,
		Status:        pgtype.Text{String: "in_progress", Valid: true},
		Priority:      pgtype.Text{String: prev.Priority, Valid: true},
		AssigneeType:  prev.AssigneeType,
		AssigneeID:    prev.AssigneeID,
		DueDate:       prev.DueDate,
		StartDate:     prev.StartDate,
		ParentIssueID: prev.ParentIssueID,
		Position:      pgtype.Float8{Float64: prev.Position, Valid: true},
	}
	handoff, wf, err := testHandler.decideIssueWorkflow(ctx, prev, &params, true, false, false, workflowCaller{})
	if err != nil || handoff == nil || handoff.failover == nil {
		t.Fatalf("pre-lock decision = %+v err=%v, want a rerouted failover handoff", handoff, err)
	}
	dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = 'anthropic'`, testWorkspaceID)
	_, _, err = testHandler.updateIssueWithStatusGuard(ctx, prev.WorkspaceID, "in_progress", params, wf, nil, true)
	if !errors.Is(err, errWorkflowChanged) {
		t.Fatalf("stale write = %v, want errWorkflowChanged", err)
	}
	if st, _, id := issueStatusAndAssignee(t, issueID); st != "todo" || id == c.googleAuthor {
		t.Fatalf("state after refused write = (%s,%s), want todo untouched", st, id)
	}
	if _, ok := loadDecision(t, issueID); ok {
		t.Fatal("refused stale write left a decision")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action IN ('workflow_failover','workflow_role','status_changed')`, issueID); n != 0 {
		t.Fatalf("refused stale write left %d activity rows", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 0 {
		t.Fatalf("refused stale write left %d tasks", n)
	}
	// Fresh decision after the breaker closed: baseline author, no decision.
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, ok := loadDecision(t, issueID); ok {
		t.Fatal("closed breaker recorded a decision on retry")
	}
}

// A stale handoff preview refuses the write and rolls everything back,
// including the decision.
func TestWorkflowFailoverDecisionStalePreviewRollsBackDecision(t *testing.T) {
	c := newFailoverAuthorCase(t)
	issueID := todoIssue(t, c, "fix(router): decision stale preview")
	seedProviderBreaker(t, "anthropic", "open")
	binding := map[string]any{"previous_assignee_type": "", "previous_assignee_id": "", "handler_type": "agent", "handler_id": c.anthropicAuthor}
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress", "handoff_preview": binding}).Want(http.StatusConflict)
	if _, ok := loadDecision(t, issueID); ok {
		t.Fatal("refused preview left a decision")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action IN ('workflow_failover','workflow_role')`, issueID); n != 0 {
		t.Fatalf("refused preview left %d activity rows", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 0 {
		t.Fatalf("refused preview left %d tasks", n)
	}
}

// With no foreign keys (repository policy), the guarded insert is what keeps an
// orphaned reference out: an agent, runtime or issue that is not in the
// workspace writes nothing and fails the caller's transaction.
func TestWorkflowFailoverDecisionRejectsOrphanedReferences(t *testing.T) {
	c := newFailoverAuthorCase(t)
	issueID := todoIssue(t, c, "fix(router): decision orphan")
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	ghost := parseUUID("00000000-0000-4000-8000-0000000000aa")
	base := service.FailoverDecision{
		OriginalAgentID: parseUUID(c.anthropicAuthor), SelectedAgentID: parseUUID(c.googleAuthor),
		SelectedRuntimeID: parseUUID(agentRuntime(t, c.googleAuthor)),
		Reason:            service.FailoverReasonProviderBreakerHold, ObservedAt: time.Now(),
	}
	cases := map[string]func(d *service.FailoverDecision, i *db.Issue){
		"original agent":   func(d *service.FailoverDecision, _ *db.Issue) { d.OriginalAgentID = ghost },
		"selected agent":   func(d *service.FailoverDecision, _ *db.Issue) { d.SelectedAgentID = ghost },
		"selected runtime": func(d *service.FailoverDecision, _ *db.Issue) { d.SelectedRuntimeID = ghost },
		"issue":            func(_ *service.FailoverDecision, i *db.Issue) { i.ID = ghost },
	}
	for name, mutate := range cases {
		d, i := base, issue
		mutate(&d, &i)
		if _, err := service.PersistWorkflowFailoverDecision(context.Background(), testHandler.Queries, i, d, "in_progress", service.FailoverRefusalEvidence{}, "", pgtype.UUID{}); err == nil {
			t.Fatalf("%s: orphaned reference was accepted", name)
		}
	}
	if _, ok := loadDecision(t, issueID); ok {
		t.Fatal("an orphan attempt left a decision row")
	}
	if _, err := service.PersistWorkflowFailoverDecision(context.Background(), testHandler.Queries, issue, base, "in_progress", service.FailoverRefusalEvidence{}, "", pgtype.UUID{}); err != nil {
		t.Fatalf("valid identities rejected: %v", err)
	}
	// A different workspace cannot name this workspace's agents.
	o := issue
	o.WorkspaceID = parseUUID("00000000-0000-4000-8000-0000000000bb")
	o.Revision++
	if _, err := service.PersistWorkflowFailoverDecision(context.Background(), testHandler.Queries, o, base, "in_progress", service.FailoverRefusalEvidence{}, "", pgtype.UUID{}); err == nil {
		t.Fatal("a decision for another workspace accepted this workspace's identities")
	}
}
