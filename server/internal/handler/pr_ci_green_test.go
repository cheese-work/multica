package handler

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A green head wakes the owner (pr_checks_passed) and, in a project
// whose step asks for it, moves the issue one workflow step.

type greenSnapshot struct {
	mu      sync.Mutex
	current ghsnapshot.PRSnapshot
}

func newGreenSnapshot(head string) *greenSnapshot {
	return &greenSnapshot{current: ghsnapshot.PRSnapshot{HeadSHA: head, BaseRef: "main", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", RollupState: "SUCCESS", HasChecks: true}}
}

func (g *greenSnapshot) get() ghsnapshot.PRSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.current
}

// set moves the PR to a new head with the given rollup, as a push would.
func (g *greenSnapshot) set(t *testing.T, prNumber int32, head, rollup string) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.current.HeadSHA, g.current.RollupState = head, rollup
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET head_sha=$2 WHERE workspace_id=$1 AND pr_number=$3`, testWorkspaceID, head, prNumber); err != nil {
		t.Fatal(err)
	}
}

func TestPRChecksPassedWakesOwnerOncePerHead(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1966001
	const prNumber int32 = 196601
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "green wake", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "green-head-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	snap := newGreenSnapshot("green-head-a")
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)
	count := func() int { return prRuleWakeups(t, fx.child.ID, agentID, "pr_checks_passed") }
	finish := func() {
		testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed',completed_at=clock_timestamp() WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, fx.child.ID)
	}

	refresh()
	if got := count(); got != 0 {
		t.Fatalf("green head with the rule off by default queued %d wakeups, want 0", got)
	}

	setWorkspacePRWakeSetting(t, "github_wake_on_ci_success", true)
	refresh()
	if got := count(); got != 1 {
		t.Fatalf("green head queued %d wakeups, want 1", got)
	}
	finish()
	refresh()
	if got := count(); got != 1 {
		t.Fatalf("same green head woke again: %d wakeups, want 1", got)
	}

	snap.set(t, prNumber, "green-head-b", "FAILURE")
	refresh()
	if got := count(); got != 1 {
		t.Fatalf("red head queued a green wakeup: %d, want 1", got)
	}

	finish() // the red head's own wakeup run would otherwise carry the next one
	snap.set(t, prNumber, "green-head-c", "SUCCESS")
	refresh()
	if got := count(); got != 2 {
		t.Fatalf("new green head queued %d wakeups in total, want 2", got)
	}
}

// contexts replaces the check runs the snapshot reports for the head.
func (g *greenSnapshot) contexts(cs ...ghsnapshot.CheckContext) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.current.Contexts = cs
}

var (
	buildDone    = ghsnapshot.CheckContext{Name: "build", Status: "completed", Conclusion: "success"}
	buildRunning = ghsnapshot.CheckContext{Name: "build", Status: "in_progress"}
	verdictWait  = ghsnapshot.CheckContext{Name: "security-gate", Status: "in_progress", IsStatusContext: true}
)

// The security-gate status stays PENDING until a verdict exists, so a head whose
// only unfinished context is that status counts as green (CHE-4938). The verdict
// arriving later turns the rollup SUCCESS on the same head and wakes nobody twice.
func TestPRChecksPassedWakesWhileOnlyVerdictPending(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1966002
	const prNumber int32 = 196602
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "verdict pending wake", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "verdict-head-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	setWorkspacePRWakeSetting(t, "github_wake_on_ci_success", true)
	snap := newGreenSnapshot("verdict-head-a")
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)
	count := func() int { return prRuleWakeups(t, fx.child.ID, agentID, "pr_checks_passed") }

	snap.set(t, prNumber, "verdict-head-a", "PENDING")
	snap.contexts(buildRunning, verdictWait)
	refresh()
	if got := count(); got != 0 {
		t.Fatalf("another check still running woke the owner: %d wakeups, want 0", got)
	}

	snap.contexts(buildDone, verdictWait)
	refresh()
	if got := count(); got != 1 {
		t.Fatalf("only the verdict pending queued %d wakeups, want 1", got)
	}

	snap.set(t, prNumber, "verdict-head-a", "SUCCESS")
	snap.contexts(buildDone, ghsnapshot.CheckContext{Name: "security-gate", Status: "completed", Conclusion: "success", IsStatusContext: true})
	refresh()
	if got := count(); got != 1 {
		t.Fatalf("verdict arriving on the same head woke again: %d wakeups, want 1", got)
	}
}

// A red run re-run to green on the same head is a new green (CHE-4938); the
// same green delivered again is not.
func TestPRChecksPassedWakesAgainAfterRedOnSameHead(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1966003
	const prNumber int32 = 196603
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "rerun green wake", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "rerun-head")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	setWorkspacePRWakeSetting(t, "github_wake_on_ci_success", true)
	snap := newGreenSnapshot("rerun-head")
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)
	count := func() int { return prRuleWakeups(t, fx.child.ID, agentID, "pr_checks_passed") }
	finish := func() {
		testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed',completed_at=clock_timestamp() WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, fx.child.ID)
	}

	refresh()
	if got := count(); got != 1 {
		t.Fatalf("green head queued %d wakeups, want 1", got)
	}
	finish()
	snap.set(t, prNumber, "rerun-head", "FAILURE")
	refresh()
	finish()
	snap.set(t, prNumber, "rerun-head", "SUCCESS")
	refresh()
	if got := count(); got != 2 {
		t.Fatalf("red then green on one head queued %d green wakeups in total, want 2", got)
	}
	finish()
	refresh()
	if got := count(); got != 2 {
		t.Fatalf("the re-run green delivered again woke again: %d, want 2", got)
	}
}

func TestCIGreenAdvancesWorkflowExactlyOneStep(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1966002
	const prNumber int32 = 196602
	fx := newPRMergeWebhookFixture(t, installationID)
	reviewer := seededReadyAgentID(t)
	// in_review is flagged too and loops back to in_progress, so a second
	// advance on the same head would show as a status flip.
	wf := createTestWorkflowSteps(t, "CI advance "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "advance_on_ci_green": true},
		{"status_key": "in_review", "advance_on_ci_green": true, "next_status_key": "in_progress",
			"handler": map[string]any{"type": "agent", "id": reviewer}, "instructions": "Review the PR."},
		{"status_key": "blocked"},
	})
	projectID := createWorkflowTestProject(t, "CI advance project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_progress', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, fx.child.ID, projectID); err != nil {
		t.Fatal(err)
	}
	linkedPRForWakeup(t, fx, installationID, prNumber, "green-adv-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	snap := newGreenSnapshot("green-adv-a")
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)
	status := func() string { s, _, _ := issueStatusAndAssignee(t, fx.child.ID); return s }
	var mu sync.Mutex
	var handoffs []map[string]string
	testHandler.Bus.Subscribe(protocol.EventIssueUpdated, func(e events.Event) {
		p, ok := e.Payload.(map[string]any)
		if !ok || p["source"] != "ci_green_advance" {
			return
		}
		if h, ok := p["workflow_handoff"].(map[string]string); ok {
			mu.Lock()
			handoffs = append(handoffs, h)
			mu.Unlock()
		}
	})

	snap.set(t, prNumber, "green-adv-a", "FAILURE")
	refresh()
	if got := status(); got != "in_progress" {
		t.Fatalf("red head moved the issue to %s", got)
	}

	snap.set(t, prNumber, "green-adv-a", "SUCCESS")
	refresh()
	got, assigneeType, assigneeID := issueStatusAndAssignee(t, fx.child.ID)
	if got != "in_review" || assigneeType != "agent" || assigneeID != reviewer {
		t.Fatalf("green head left the issue at %s/%s/%s, want in_review handed to %s", got, assigneeType, assigneeID, reviewer)
	}
	if n := countPendingTasksForAgent(t, fx.child.ID, reviewer); n != 1 {
		t.Fatalf("handoff queued %d runs for the next step's handler, want 1", n)
	}
	mu.Lock()
	if len(handoffs) != 1 || handoffs[0]["run"] != "true" || handoffs[0]["to_id"] != reviewer {
		t.Fatalf("ci_green_advance workflow_handoff payloads = %v, want one run=true to %s", handoffs, reviewer)
	}
	if _, ok := handoffs[0]["run_reason"]; ok {
		t.Fatalf("ci_green_advance payload carries run_reason %q; the advance never suppresses a run", handoffs[0]["run_reason"])
	}
	mu.Unlock()

	refresh()
	if got := status(); got != "in_review" {
		t.Fatalf("same green head advanced again to %s", got)
	}
	// Back on a flagged step at the same head: spent, not re-armed.
	testPool.Exec(context.Background(), `UPDATE issue SET status='in_progress' WHERE id=$1`, fx.child.ID)
	refresh()
	if got := status(); got != "in_progress" {
		t.Fatalf("a head that already advanced the issue advanced it again to %s", got)
	}

	snap.set(t, prNumber, "green-adv-b", "SUCCESS")
	refresh()
	if got := status(); got != "in_review" {
		t.Fatalf("new green head left the issue at %s, want in_review", got)
	}
}

// FP-01: the real incident returns to in_progress after PASS, invalidating the
// verdict while leaving the PR head unchanged. A later green CI advance must
// expose an actionable hold instead of silently suppressing the review run.
func TestCIGreenSameHeadInvalidatedPassHasActionableOutcome(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1966091
	const prNumber int32 = 196691
	const head = "8bdd4729de622e503e92031aed99bfae9c404489"
	fx := newPRMergeWebhookFixture(t, installationID)
	reviewer := seededReadyAgentID(t)
	createTestCustomStatus(t, "agent_review", "in_review")
	wf := createTestWorkflowSteps(t, "Same head PASS hold "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "advance_on_ci_green": true, "next_status_key": "agent_review"},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": reviewer}, "instructions": "Review the PR."},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": reviewer}, "instructions": "Reconcile the prior review."},
	})
	projectID := createWorkflowTestProject(t, "Same head PASS hold project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_review', assignee_type='agent', assignee_id=$3 WHERE id=$1`, fx.child.ID, projectID, reviewer); err != nil {
		t.Fatal(err)
	}
	linkedPRForWakeup(t, fx, installationID, prNumber, "incident-head")
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET head_sha=$2 WHERE workspace_id=$1 AND pr_number=$3`, testWorkspaceID, head, prNumber); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content) VALUES ($1, $2, 'agent', $3, $4)`, fx.child.ID, testWorkspaceID, reviewer, "**Verdict: PASS**\nReviewer: test-reviewer\nCandidate: `"+head+"`\n\nFindings: none."); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details, created_at) VALUES ($1, $2, 'agent', $3, 'review_passed', jsonb_build_object('findings', '[]'::text, 'pull_request_id', '', 'head_sha', $4::text), now()-interval '2 minutes')`, testWorkspaceID, fx.child.ID, reviewer, head); err != nil {
		t.Fatal(err)
	}
	if got := testHandler.TaskService.ResolveIssueReviewSHA(context.Background(), parseUUID(fx.child.ID)); got != head {
		t.Fatalf("resolved review head = %q, want incident head %q", got, head)
	}
	if got, err := testHandler.Queries.LastVerdictHeadSHA(context.Background(), parseUUID(fx.child.ID)); err != nil || got != head {
		t.Fatalf("latest verdict head = %q, err=%v, want incident head %q", got, err, head)
	}
	// This transition is the incident's invalidator; the head remains H.
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='in_progress' WHERE id=$1`, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details, created_at) VALUES ($1, $2, 'system', 'status_changed', '{"from":"in_review","to":"in_progress"}'::jsonb, now()-interval '1 minute')`, testWorkspaceID, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	snap := newGreenSnapshot(head)
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)
	var handoff map[string]string
	testHandler.Bus.Subscribe(protocol.EventIssueUpdated, func(e events.Event) {
		p, ok := e.Payload.(map[string]any)
		if !ok || p["source"] != "ci_green_advance" {
			return
		}
		if h, ok := p["workflow_handoff"].(map[string]string); ok {
			handoff = h
		}
	})
	refresh()
	if got := handoff["run_reason"]; got != "review_head_answered" {
		t.Fatalf("CI handoff run_reason = %q, payload=%v; want an owner-visible review_head_answered hold", got, handoff)
	}
	if got := handoff["head_sha"]; got != head {
		t.Fatalf("CI hold head_sha = %q, payload=%v; want %q", got, handoff, head)
	}
	if got := handoff["decline_reason"]; got == "" {
		t.Fatalf("CI hold has no decline_reason: %v", handoff)
	}
}

// FP-01 API path: returning through the real issue update handler must expose
// the same hold as the CI edge when the prior PASS was invalidated on H.
func TestAPISameHeadInvalidatedPassHasActionableOutcome(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1966092
	const prNumber int32 = 196692
	const head = "8bdd4729de622e503e92031aed99bfae9c404489"
	fx := newPRMergeWebhookFixture(t, installationID)
	reviewer := seededReadyAgentID(t)
	createTestCustomStatus(t, "agent_review", "started")
	wf := createTestWorkflowSteps(t, "Same head PASS API hold "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress"},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": reviewer}, "instructions": "Review the PR."},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": reviewer}, "instructions": "Reconcile the prior review."},
	})
	projectID := createWorkflowTestProject(t, "Same head PASS API project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_progress', assignee_type='agent', assignee_id=$3 WHERE id=$1`, fx.child.ID, projectID, reviewer); err != nil {
		t.Fatal(err)
	}
	linkedPRForWakeup(t, fx, installationID, prNumber, "incident-api-head")
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET head_sha=$2 WHERE workspace_id=$1 AND pr_number=$3`, testWorkspaceID, head, prNumber); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content) VALUES ($1, $2, 'agent', $3, $4)`, fx.child.ID, testWorkspaceID, reviewer, "**Verdict: PASS**\nReviewer: test-reviewer\nCandidate: `"+head+"`\n\nFindings: none."); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details) VALUES ($1, $2, 'agent', $3, 'review_passed', jsonb_build_object('findings', '[]'::text, 'pull_request_id', '', 'head_sha', $4::text))`, testWorkspaceID, fx.child.ID, reviewer, head); err != nil {
		t.Fatal(err)
	}
	// Model the observed system-blocked stale snapshot followed by its return
	// to in_progress. The candidate head stays H and the PASS is now void.
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='blocked' WHERE id=$1`, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='in_progress' WHERE id=$1`, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'status_changed', '{"from":"blocked","to":"in_progress"}'::jsonb)`, testWorkspaceID, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	setColumnHandoff(t, projectID, "agent_review", handToAgent(reviewer, "Review the PR.")).Want(http.StatusOK)
	updateIssueForTest(t, fx.child.ID, map[string]any{"status": "agent_review"}).Want(http.StatusOK)
	firstTasks := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status IN ('queued','running')`, fx.child.ID)
	if firstTasks != 1 {
		t.Fatalf("first blocked reconciliation task count = %d, want 1", firstTasks)
	}
	// FP-02: a blocked owner return followed by the same entry must remain at
	// the one named hold rather than starting another reconciliation pair.
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='in_progress' WHERE id=$1`, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'status_changed', '{"from":"blocked","to":"in_progress"}'::jsonb)`, testWorkspaceID, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	updateIssueForTest(t, fx.child.ID, map[string]any{"status": "agent_review"}).Want(http.StatusOK)
	// The durable status activity is the API's observable handoff result.
	var details map[string]any
	if err := testPool.QueryRow(context.Background(), `SELECT details FROM activity_log WHERE issue_id=$1 AND action='status_changed' ORDER BY created_at DESC LIMIT 1`, fx.child.ID).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status IN ('queued','running')`, fx.child.ID); n != firstTasks {
		t.Fatalf("FP-02 repeated hold changed active reconciliation tasks from %d to %d", firstTasks, n)
	}
	if got := details["to"]; got != "blocked" {
		t.Fatalf("FP-01/FP-02 API cycle ended at %v, want the single configured reconciliation hold; activity=%v", got, details)
	}
	if got := details["handoff_run_reason"]; got != "review_head_answered" {
		t.Fatalf("API hold reason = %v, want review_head_answered; activity=%v", got, details)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='review_head_answered' AND details->>'head_sha'=$2`, fx.child.ID, head); n != 1 {
		t.Fatalf("FP-02 review_head_answered records = %d, want exactly 1", n)
	}
	// Reasserting the configured reviewer while entering the review step must
	// take the same incident hold as an ordinary status-only entry. Simulate a
	// review-capable issue state, then reassert the current assignee and status.
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='agent_review' WHERE id=$1`, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	updateIssueForTest(t, fx.child.ID, map[string]any{
		"status": "agent_review", "assignee_type": "agent", "assignee_id": reviewer,
	}).Want(http.StatusOK)
	if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != "blocked" {
		t.Fatalf("same-assignee review entry left the issue at %s, want the configured incident hold", got)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status IN ('queued','running')`, fx.child.ID); n != firstTasks {
		t.Fatalf("same-assignee review entry changed active reconciliation tasks from %d to %d", firstTasks, n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='review_head_answered' AND details->>'head_sha'=$2`, fx.child.ID, head); n != 1 {
		t.Fatalf("same-assignee review entry recorded %d holds, want the original single hold", n)
	}
	// Batch writes share the workflow entry resolver and must not bypass the
	// hold when they reassert the current reviewer and status.
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='agent_review' WHERE id=$1`, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	code, batch, raw := batchUpdate(t, map[string]any{
		"issue_ids": []string{fx.child.ID},
		"updates": map[string]any{
			"status": "agent_review", "assignee_type": "agent", "assignee_id": reviewer,
		},
	})
	if code != http.StatusOK || batch.Updated != 1 {
		t.Fatalf("same-assignee review batch = %d %s, want 200 with one updated issue", code, raw)
	}
	if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != "blocked" {
		t.Fatalf("same-assignee review batch left the issue at %s, want the configured incident hold", got)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status IN ('queued','running')`, fx.child.ID); n != firstTasks {
		t.Fatalf("same-assignee review batch changed active reconciliation tasks from %d to %d", firstTasks, n)
	}
}

func TestCIGreenDoesNotAdvanceUnflaggedStep(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1966003
	const prNumber int32 = 196603
	fx := newPRMergeWebhookFixture(t, installationID)
	wf := createTestWorkflowSteps(t, "CI no advance "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"}, {"status_key": "in_progress"}, {"status_key": "in_review"}, {"status_key": "blocked"},
	})
	projectID := createWorkflowTestProject(t, "CI no advance project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_progress' WHERE id=$1`, fx.child.ID, projectID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "green-flat-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	refresh := startSnapshotRefresh(t, installationID, prNumber, newGreenSnapshot("green-flat-a").get)
	refresh()
	if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != "in_progress" {
		t.Fatalf("a step without the option moved to %s", got)
	}
}

// An explicit pr.checks_green edge advances the issue like advance_on_ci_green
// does, to the edge's own target, and an edge on another guard does not.
func TestCIGreenEdgeAdvancesToItsTarget(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1966004
	const prNumber int32 = 196604
	fx := newPRMergeWebhookFixture(t, installationID)
	wf := createTestWorkflowSteps(t, "CI edge "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "edges": []map[string]any{
			{"to": "blocked", "guard": "pr.checks_red", "timeout": "72h"},
			{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h"},
		}},
		{"status_key": "in_review"},
		{"status_key": "blocked"},
	})
	projectID := createWorkflowTestProject(t, "CI edge project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_progress', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, fx.child.ID, projectID); err != nil {
		t.Fatal(err)
	}
	linkedPRForWakeup(t, fx, installationID, prNumber, "green-edge-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	snap := newGreenSnapshot("green-edge-a")
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)
	status := func() string { s, _, _ := issueStatusAndAssignee(t, fx.child.ID); return s }

	snap.set(t, prNumber, "green-edge-a", "PENDING")
	refresh()
	if got := status(); got != "in_progress" {
		t.Fatalf("pending checks moved the issue to %s", got)
	}
	snap.set(t, prNumber, "green-edge-a", "SUCCESS")
	refresh()
	if got := status(); got != "in_review" {
		t.Fatalf("green head left the issue at %s, want in_review", got)
	}
}

// A ready PR with green checks satisfies pr.ready and pr.checks_green; the
// first edge in list order wins, as in the ordered evaluator.
func TestCIGreenAdvanceFollowsEdgeOrder(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1966005
	const prNumber int32 = 196605
	fx := newPRMergeWebhookFixture(t, installationID)
	wf := createTestWorkflowSteps(t, "CI edge order "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "edges": []map[string]any{
			{"to": "blocked", "guard": "pr.ready", "timeout": "72h"},
			{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h"},
		}},
		{"status_key": "in_review"},
		{"status_key": "blocked"},
	})
	projectID := createWorkflowTestProject(t, "CI edge order project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_progress', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, fx.child.ID, projectID); err != nil {
		t.Fatal(err)
	}
	linkedPRForWakeup(t, fx, installationID, prNumber, "green-order-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	snap := newGreenSnapshot("green-order-a")
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)
	snap.set(t, prNumber, "green-order-a", "SUCCESS")
	refresh()
	if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != "blocked" {
		t.Fatalf("green head moved the issue to %s, want blocked (the first matching edge, pr.ready)", got)
	}
}

// The handoff form knows nothing of edges, so saving a handoff through it
// keeps the edges the step already has; an invalid edge is refused on write.
func TestHandoffSaveKeepsEdgesAndValidatesThem(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	wf := createTestWorkflowSteps(t, "Edge keep "+workflowTestSuffix(), []map[string]any{
		{"status_key": "in_progress", "edges": []map[string]any{{"to": "blocked", "guard": "pr.checks_red", "timeout": "24h"}}},
		{"status_key": "blocked"},
	})
	var saved IssueWorkflowResponse
	setWorkflowHandoff(t, wf.ID, "in_progress", map[string]any{
		"handler": map[string]any{"type": "none"}, "advance_on_ci_green": true,
	}).Want(http.StatusOK).JSON(&saved)
	for _, s := range saved.Steps {
		if s.StatusKey == "in_progress" && (len(s.Edges) != 1 || s.Edges[0].Guard != "pr.checks_red") {
			t.Fatalf("handoff save left edges %+v, want the stored pr.checks_red edge", s.Edges)
		}
	}
	createBad := workflowRequest("POST", "/api/issue-workflows", map[string]any{
		"name":  "Bad edge " + workflowTestSuffix(),
		"steps": []map[string]any{{"status_key": "in_progress", "edges": []map[string]any{{"to": "done", "guard": "pr.merged"}}}},
	})
	testutil.Call(t, testHandler.CreateIssueWorkflow, createBad).Want(http.StatusBadRequest)
}

// The default workflow keeps a parent in in_progress while a sub-issue is open
// (step 5), so a green PR on the parent must not advance it until every child
// is done or closed. No children advances as before.
func TestCIGreenAdvanceWaitsForOpenChildren(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	cases := []struct {
		name     string
		children []string
		want     string
	}{
		{"open child", []string{"in_progress"}, "in_progress"},
		{"one open of two", []string{"done", "todo"}, "in_progress"},
		{"all done or cancelled", []string{"done", "cancelled"}, "in_review"},
		{"no children", nil, "in_review"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installationID := int64(1966010 + i)
			prNumber := int32(196610 + i)
			fx := newPRMergeWebhookFixture(t, installationID)
			wf := createTestWorkflowSteps(t, "CI children "+workflowTestSuffix(), []map[string]any{
				{"status_key": "backlog"},
				{"status_key": "in_progress", "edges": []map[string]any{
					{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h"},
				}},
				{"status_key": "in_review"},
				{"status_key": "blocked"},
			})
			projectID := createWorkflowTestProject(t, "CI children project")
			setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
			if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_progress', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, fx.child.ID, projectID); err != nil {
				t.Fatal(err)
			}
			for _, status := range tc.children {
				var childID string
				if err := testPool.QueryRow(context.Background(), `
					INSERT INTO issue (workspace_id, creator_type, creator_id, title, status, priority, number, position, parent_issue_id)
					VALUES ($1, 'member', $2, 'CHE-5701 sub-issue', $4, 'none',
					        (SELECT COALESCE(MAX(number), 0) + 1 FROM issue WHERE workspace_id = $1), 0, $3)
					RETURNING id
				`, testWorkspaceID, testUserID, fx.child.ID, status).Scan(&childID); err != nil {
					t.Fatalf("create %s sub-issue: %v", status, err)
				}
				t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, childID) })
			}
			linkedPRForWakeup(t, fx, installationID, prNumber, "green-kids-a")
			setWorkspacePRWakeSetting(t, "github_enabled", true)
			refresh := startSnapshotRefresh(t, installationID, prNumber, newGreenSnapshot("green-kids-a").get)
			refresh()
			if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != tc.want {
				t.Fatalf("green head with sub-issues %v left the issue at %s, want %s", tc.children, got, tc.want)
			}
		})
	}
}

// Workflow step 2 has the author push a draft PR early, so a green draft must
// not move the issue to agent_review before the author says the work is ready
// (CHE-5741): the issue metadata marker ready_for_review=true. A PR that is
// not draft needs no marker, and the marker is spent by the move so a fix
// round must set it again.
func TestCIGreenAdvanceDraftPRNeedsReadyMarker(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	cases := []struct {
		name     string
		prState  string
		metadata string
		want     string
	}{
		{"draft, no marker", "draft", `{}`, "in_progress"},
		{"draft, marker false", "draft", `{"ready_for_review": false}`, "in_progress"},
		{"draft, marker set", "draft", `{"ready_for_review": true}`, "in_review"},
		{"open, no marker", "open", `{}`, "in_review"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installationID := int64(1966020 + i)
			prNumber := int32(196620 + i)
			fx := newPRMergeWebhookFixture(t, installationID)
			wf := createTestWorkflowSteps(t, "CI ready marker "+workflowTestSuffix(), []map[string]any{
				{"status_key": "backlog"},
				{"status_key": "in_progress", "edges": []map[string]any{
					{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h"},
				}},
				{"status_key": "in_review"},
				{"status_key": "blocked"},
			})
			projectID := createWorkflowTestProject(t, "CI ready marker project")
			setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
			if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, status='in_progress', assignee_type=NULL, assignee_id=NULL, metadata=$3::jsonb WHERE id=$1`, fx.child.ID, projectID, tc.metadata); err != nil {
				t.Fatal(err)
			}
			linkedPRForWakeup(t, fx, installationID, prNumber, "green-ready-a")
			if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET state=$2 WHERE pr_number=$1 AND installation_id=$3`, prNumber, tc.prState, installationID); err != nil {
				t.Fatal(err)
			}
			setWorkspacePRWakeSetting(t, "github_enabled", true)
			refresh := startSnapshotRefresh(t, installationID, prNumber, newGreenSnapshot("green-ready-a").get)
			refresh()
			if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != tc.want {
				t.Fatalf("green %s PR with metadata %s left the issue at %s, want %s", tc.prState, tc.metadata, got, tc.want)
			}
			if tc.want == "in_review" && tc.prState == "draft" {
				var marker bool
				if err := testPool.QueryRow(context.Background(), `SELECT metadata ? 'ready_for_review' FROM issue WHERE id=$1`, fx.child.ID).Scan(&marker); err != nil {
					t.Fatal(err)
				}
				if marker {
					t.Fatalf("the move left ready_for_review set; the next fix round would skip the author's marker")
				}
			}
		})
	}
}

// The marker covers one handoff. A manual move out of the author step (the
// author set it, CI was already green, so they moved the issue by hand) spends
// it too: when review returns the issue to in_progress, a green draft waits for
// a fresh marker, and a marker set after the move is kept (CHE-5741).
func TestCIGreenReadyMarkerIsSpentByAManualHandoff(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1966030
	const prNumber int32 = 196630
	fx := newPRMergeWebhookFixture(t, installationID)
	wf := createTestWorkflowSteps(t, "CI ready marker spent "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "edges": []map[string]any{
			{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h"},
		}},
		{"status_key": "in_review"},
		{"status_key": "blocked"},
	})
	projectID := createWorkflowTestProject(t, "CI ready marker spent project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE issue SET project_id=$2, status='in_progress', assignee_type=NULL, assignee_id=NULL, metadata='{"ready_for_review": true}'::jsonb WHERE id=$1`, fx.child.ID, projectID); err != nil {
		t.Fatal(err)
	}
	linkedPRForWakeup(t, fx, installationID, prNumber, "green-spent-a")
	if _, err := testPool.Exec(ctx, `UPDATE github_pull_request SET state='draft' WHERE pr_number=$1 AND installation_id=$2`, prNumber, installationID); err != nil {
		t.Fatal(err)
	}
	// Manual handoff and the review's return, before any green snapshot lands.
	for _, status := range []string{"in_review", "in_progress"} {
		if _, err := testPool.Exec(ctx, `UPDATE issue SET status=$2 WHERE id=$1`, fx.child.ID, status); err != nil {
			t.Fatal(err)
		}
	}
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	refresh := startSnapshotRefresh(t, installationID, prNumber, newGreenSnapshot("green-spent-a").get)
	refresh()
	if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != "in_progress" {
		t.Fatalf("green draft advanced to %s on a marker the manual handoff should have spent", got)
	}
	if _, err := testPool.Exec(ctx, `UPDATE issue SET metadata=metadata||'{"ready_for_review": true}'::jsonb WHERE id=$1`, fx.child.ID); err != nil {
		t.Fatal(err)
	}
	refresh()
	if got, _, _ := issueStatusAndAssignee(t, fx.child.ID); got != "in_review" {
		t.Fatalf("green draft with a fresh marker left the issue at %s, want in_review", got)
	}
}
