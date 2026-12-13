package handler

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// Level-triggered workflow edges (CHE-2152): entering a step with fact-guarded
// edges creates a watch, and the scheduler moves the issue when a guard
// holds, a deadline passes, or a PR closes without merging.

// edgeCase is a parent issue sitting in a project whose workflow has the
// given steps, with a child that carries the PR.
type edgeCase struct {
	fx         prMergeWebhookFixture
	workflowID string
	issueID    string
}

// newEdgeCase puts fx.parent in a project on a workflow with steps and leaves
// it at backlog; enter moves it onto a step as a person would.
func newEdgeCase(t *testing.T, installationID int64, steps []map[string]any) edgeCase {
	t.Helper()
	giveBackRunBudgetHooks()
	seedTestCatalog(t)
	// The stored pr.merged edges these tests move on need the setting off: a
	// chosen status refuses a new edge and bridges a stored one (CHE-5245).
	setWorkspacePRMergeStatusForTest(t, "none")
	fx := newPRMergeWebhookFixture(t, installationID)
	wf := createTestWorkflowSteps(t, "Edges "+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "Edges project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET project_id=$2, status='backlog', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, fx.parent.ID, projectID); err != nil {
		t.Fatal(err)
	}
	return edgeCase{fx: fx, workflowID: wf.ID, issueID: fx.parent.ID}
}

func (c edgeCase) enter(t *testing.T, status string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status=$2 WHERE id=$1`, c.issueID, status); err != nil {
		t.Fatal(err)
	}
}

func (c edgeCase) status(t *testing.T) string {
	t.Helper()
	s, _, _ := issueStatusAndAssignee(t, c.issueID)
	return s
}

func (c edgeCase) watches(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM issue_wakeup WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
}

// tick runs one scheduler pass, which evaluates every due watch.
func tickEdges(t *testing.T) {
	t.Helper()
	if err := (&service.IssueWakeupService{Tasks: testHandler.TaskService}).TickWorkspaces(context.Background(), parseUUID(testWorkspaceID)); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func setChildPR(t *testing.T, childID, state string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET state=$2 WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id=$1)`, childID, state); err != nil {
		t.Fatal(err)
	}
}

var mergeEdgeSteps = []map[string]any{
	{"status_key": "backlog"},
	{"status_key": "todo"},
	{"status_key": "in_progress", "edges": []map[string]any{
		{"to": "in_review", "guard": "pr.merged", "timeout": "72h", "on_timeout": "todo"},
	}},
	{"status_key": "in_review"},
	{"status_key": "blocked"},
}

func TestEdgesMergedBeforeEntryMovesOnFirstTick(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152001
	c := newEdgeCase(t, installationID, mergeEdgeSteps)
	linkedPRForWakeup(t, c.fx, installationID, 215201, "edge-a")
	setChildPR(t, c.fx.child.ID, "merged")
	c.enter(t, "in_progress")
	if got := c.watches(t); got != 1 {
		t.Fatalf("entering a step with a fact edge made %d watches, want 1", got)
	}
	tickEdges(t)
	if got := c.status(t); got != "in_review" {
		t.Fatalf("PR merged before entry left the issue at %s, want in_review", got)
	}
	if got := c.watches(t); got != 0 {
		t.Fatalf("a step without edges kept %d watches, want 0", got)
	}
}

func TestEdgesWaitThenTimeOutToOnTimeout(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152002
	c := newEdgeCase(t, installationID, mergeEdgeSteps)
	linkedPRForWakeup(t, c.fx, installationID, 215202, "edge-b")
	c.enter(t, "in_progress")
	tickEdges(t)
	if got := c.status(t); got != "in_progress" {
		t.Fatalf("open PR inside the timeout moved the issue to %s", got)
	}
	if got := c.watches(t); got != 1 {
		t.Fatalf("waiting issue has %d watches, want 1", got)
	}
	// Entered 100h ago: past the 72h deadline.
	testPool.Exec(context.Background(), `UPDATE issue_wakeup SET created_at=now()-interval '100 hours', next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	tickEdges(t)
	if got := c.status(t); got != "todo" {
		t.Fatalf("timed out issue is at %s, want on_timeout todo", got)
	}
}

func TestEdgesClosedUnmergedFallsBackToBlocked(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152003
	c := newEdgeCase(t, installationID, mergeEdgeSteps)
	linkedPRForWakeup(t, c.fx, installationID, 215203, "edge-c")
	c.enter(t, "in_progress")
	setChildPR(t, c.fx.child.ID, "closed")
	testPool.Exec(context.Background(), `UPDATE issue_wakeup SET next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	tickEdges(t)
	if got := c.status(t); got != "blocked" {
		t.Fatalf("PR closed without merging left the issue at %s, want blocked", got)
	}
	// The block names its rule, so nobody has to guess the cause (CHE-12747).
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='system' AND content LIKE '%workflow_edge (closed_unmerged)%'`, c.issueID); got != 1 {
		t.Fatalf("closed-unmerged block left %d system notices, want 1", got)
	}
}

func TestEdgesMoveToNonBlockedStatusPostsNoBlockNotice(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152099
	c := newEdgeCase(t, installationID, mergeEdgeSteps)
	linkedPRForWakeup(t, c.fx, installationID, 215299, "edge-z")
	setChildPR(t, c.fx.child.ID, "merged")
	c.enter(t, "in_progress")
	tickEdges(t)
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='system' AND content LIKE '%Blocked by the workflow engine%'`, c.issueID); got != 0 {
		t.Fatalf("a move to in_review posted %d block notices, want 0", got)
	}
}

func TestEdgesChildPRCountsUnlessRuleIsOff(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152004
	for _, tc := range []struct {
		name    string
		include bool
		want    string
	}{{"children count", true, "in_review"}, {"children ignored", false, "in_progress"}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newEdgeCase(t, installationID+int64(map[bool]int{true: 0, false: 1}[tc.include]), mergeEdgeSteps)
			if _, err := testPool.Exec(context.Background(), `UPDATE issue_workflow SET include_child_prs=$2 WHERE id=$1`, c.workflowID, tc.include); err != nil {
				t.Fatal(err)
			}
			linkedPRForWakeup(t, c.fx, installationID+int64(map[bool]int{true: 0, false: 1}[tc.include]), 215204+int32(map[bool]int{true: 0, false: 1}[tc.include]), "edge-d")
			setChildPR(t, c.fx.child.ID, "merged")
			c.enter(t, "in_progress")
			tickEdges(t)
			if got := c.status(t); got != tc.want {
				t.Fatalf("include_child_prs=%v left the parent at %s, want %s", tc.include, got, tc.want)
			}
		})
	}
}

func TestEdgesNoWatchWithoutFactEdges(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 2152006, []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "advance_on_ci_green": true, "next_status_key": "in_review"},
		{"status_key": "in_review"},
		{"status_key": "blocked"},
	})
	c.enter(t, "in_progress")
	if got := c.watches(t); got != 0 {
		t.Fatalf("legacy-only step made %d watches, want 0: the engine reads explicit edges only", got)
	}
}

func TestEdgesWatchEndsWhenIssueLeavesStep(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 2152007, mergeEdgeSteps)
	c.enter(t, "in_progress")
	if got := c.watches(t); got != 1 {
		t.Fatalf("watches = %d, want 1", got)
	}
	c.enter(t, "todo")
	if got := c.watches(t); got != 0 {
		t.Fatalf("leaving the step kept %d watches, want 0", got)
	}
}

// A watch whose issue sits on another status than the one it was written for
// is dropped without moving anything.
func TestEdgesStaleWatchIsDropped(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152008
	c := newEdgeCase(t, installationID, mergeEdgeSteps)
	linkedPRForWakeup(t, c.fx, installationID, 215208, "edge-e")
	setChildPR(t, c.fx.child.ID, "merged")
	c.enter(t, "in_progress")
	testPool.Exec(context.Background(), `UPDATE issue_wakeup SET condition_state='todo', next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	tickEdges(t)
	if got := c.status(t); got != "in_progress" {
		t.Fatalf("a stale watch moved the issue to %s", got)
	}
	if got := c.watches(t); got != 0 {
		t.Fatalf("stale watch kept: %d rows", got)
	}
}

func TestEdgesPausedProjectHoldsIssue(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152011
	c := newEdgeCase(t, installationID, mergeEdgeSteps)
	linkedPRForWakeup(t, c.fx, installationID, 215211, "edge-f")
	setChildPR(t, c.fx.child.ID, "merged")
	c.enter(t, "in_progress")
	testPool.Exec(context.Background(), `UPDATE project SET status='paused' WHERE id=(SELECT project_id FROM issue WHERE id=$1)`, c.issueID)
	testPool.Exec(context.Background(), `UPDATE issue_wakeup SET next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	tickEdges(t)
	if got := c.status(t); got != "in_progress" {
		t.Fatalf("paused project moved the issue to %s", got)
	}
	if got := c.watches(t); got != 1 {
		t.Fatalf("paused project left %d watches, want the watch kept", got)
	}
}

// A green head moves the issue once; back on the step at the same head it
// stays, because that head is spent.
func TestEdgesGreenEdgeAdvancesOncePerHead(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152012
	c := newEdgeCase(t, installationID, []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "edges": []map[string]any{
			{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h", "on_timeout": "todo"},
		}},
		{"status_key": "in_review"},
		{"status_key": "todo"},
		{"status_key": "blocked"},
	})
	linkedPRForWakeup(t, c.fx, installationID, 215212, "edge-g")
	testPool.Exec(context.Background(), `UPDATE github_pull_request SET checks_rollup_state='SUCCESS', snapshot_head_sha=head_sha WHERE workspace_id=$1 AND pr_number=215212`, testWorkspaceID)
	// The child that carries the PR is closed: an open child holds the edge (CHE-6466).
	testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, c.fx.child.ID)
	c.enter(t, "in_progress")
	tickEdges(t)
	if got := c.status(t); got != "in_review" {
		t.Fatalf("green head left the issue at %s, want in_review", got)
	}
	c.enter(t, "in_progress")
	testPool.Exec(context.Background(), `UPDATE issue_wakeup SET next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	tickEdges(t)
	if got := c.status(t); got != "in_progress" {
		t.Fatalf("a spent head advanced the issue again to %s", got)
	}
	// The spent head no longer blocks the deadline.
	testPool.Exec(context.Background(), `UPDATE issue_wakeup SET created_at=now()-interval '100 hours', next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	tickEdges(t)
	if got := c.status(t); got != "todo" {
		t.Fatalf("spent head with a passed deadline left the issue at %s, want on_timeout todo", got)
	}
}

// The edge watcher reads the same ready marker: a green draft PR holds the
// issue until the author sets it, and the move spends it (CHE-5741).
func TestEdgesGreenDraftPRNeedsReadyMarker(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2152020
	c := newEdgeCase(t, installationID, []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "edges": []map[string]any{
			{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h", "on_timeout": "todo"},
		}},
		{"status_key": "in_review"},
		{"status_key": "todo"},
		{"status_key": "blocked"},
	})
	linkedPRForWakeup(t, c.fx, installationID, 215220, "edge-draft")
	testPool.Exec(context.Background(), `UPDATE github_pull_request SET state='draft', checks_rollup_state='SUCCESS', snapshot_head_sha=head_sha WHERE workspace_id=$1 AND pr_number=215220`, testWorkspaceID)
	// The child that carries the PR is closed: an open child holds the edge (CHE-6466).
	testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, c.fx.child.ID)
	c.enter(t, "in_progress")
	tickEdges(t)
	if got := c.status(t); got != "in_progress" {
		t.Fatalf("green draft PR without the ready marker left the issue at %s, want in_progress", got)
	}
	testPool.Exec(context.Background(), `UPDATE issue SET metadata='{"ready_for_review": true}'::jsonb WHERE id=$1`, c.issueID)
	testPool.Exec(context.Background(), `UPDATE issue_wakeup SET next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	tickEdges(t)
	if got := c.status(t); got != "in_review" {
		t.Fatalf("green draft PR with the ready marker left the issue at %s, want in_review", got)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM issue WHERE id=$1 AND metadata ? 'ready_for_review'`, c.issueID); n != 0 {
		t.Fatal("the move left ready_for_review set")
	}
}

// Hand-made wakeups on an issue in a watched step are not the engine's.
func TestEdgesLeaveHandMadeWakeupsAlone(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 2152013, mergeEdgeSteps)
	agentID := seededReadyAgentID(t)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `INSERT INTO issue_wakeup (id, workspace_id, issue_id, agent_id, instruction, kind, mode, next_fire_at, timezone)
		VALUES (gen_random_uuid(), $1, $2, $3, 'hand made', 'at', 'once', now()+interval '1 day', 'UTC')`, testWorkspaceID, c.issueID, agentID); err != nil {
		t.Fatal(err)
	}
	c.enter(t, "in_progress")
	c.enter(t, "todo")
	c.enter(t, "in_progress")
	if n := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup WHERE issue_id=$1 AND system_rule IS NULL`, c.issueID); n != 1 {
		t.Fatalf("hand-made wakeups = %d, want the 1 left untouched", n)
	}
}

func TestRunBudgetRefusesDerivedRunAndBlocksIssue(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 2152009, mergeEdgeSteps)
	agentID := seededReadyAgentID(t)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE issue_workflow SET max_runs_per_issue=2, run_budget_since=now()-interval '1 hour' WHERE id=$1`, c.workflowID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `UPDATE issue SET status='in_progress', assignee_type='agent', assignee_id=$2 WHERE id=$1`, c.issueID, agentID); err != nil {
		t.Fatal(err)
	}
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(c.issueID))
	if err != nil {
		t.Fatal(err)
	}
	finish := func() {
		testPool.Exec(ctx, `UPDATE agent_task_queue SET status='completed',completed_at=clock_timestamp() WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, c.issueID)
	}
	for i := 0; i < 2; i++ {
		if _, err := testHandler.TaskService.EnqueueTaskForIssue(ctx, issue); err != nil {
			t.Fatalf("run %d inside the budget refused: %v", i+1, err)
		}
		finish()
	}
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(ctx, issue); !errors.Is(err, service.ErrRunBudgetExhausted) {
		t.Fatalf("third run = %v, want ErrRunBudgetExhausted", err)
	}
	// The block runs after the refusal: status, then reason, then the
	// activity row. Wait for the last write before reading the others.
	activityRows := func() int {
		return dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='run_budget_exhausted'`, c.issueID)
	}
	deadline := time.Now().Add(5 * time.Second)
	for activityRows() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := c.status(t); got != "blocked" {
		t.Fatalf("exhausted issue is %s, want blocked", got)
	}
	var reason string
	testPool.QueryRow(ctx, `SELECT COALESCE(metadata->>'blocked_reason','') FROM issue WHERE id=$1`, c.issueID).Scan(&reason)
	if reason != "run-budget" {
		t.Fatalf("blocked_reason = %q, want run-budget", reason)
	}
	if n := activityRows(); n != 1 {
		t.Fatalf("run_budget_exhausted activity rows = %d, want 1", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1`, c.issueID); n != 2 {
		t.Fatalf("issue has %d runs, want the 2 the budget allowed", n)
	}

	// A person moving the issue on clears the reason and starts a new budget.
	if _, err := testPool.Exec(ctx, `UPDATE issue SET status='in_progress' WHERE id=$1`, c.issueID); err != nil {
		t.Fatal(err)
	}
	testPool.QueryRow(ctx, `SELECT COALESCE(metadata->>'blocked_reason','') FROM issue WHERE id=$1`, c.issueID).Scan(&reason)
	if reason != "" {
		t.Fatalf("blocked_reason after leaving blocked = %q, want cleared", reason)
	}
}

func TestRunBudgetNamedRunBypasses(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 2152010, mergeEdgeSteps)
	agentID := seededReadyAgentID(t)
	ctx := context.Background()
	testPool.Exec(ctx, `UPDATE issue_workflow SET max_runs_per_issue=1, run_budget_since=now()-interval '1 hour' WHERE id=$1`, c.workflowID)
	testPool.Exec(ctx, `UPDATE issue SET status='in_progress' WHERE id=$1`, c.issueID)
	issue, _ := testHandler.Queries.GetIssue(ctx, parseUUID(c.issueID))
	if _, err := testHandler.TaskService.EnqueueTaskForMention(ctx, issue, parseUUID(agentID), pgtype.UUID{}, service.OriginNamed); err != nil {
		t.Fatalf("first named run: %v", err)
	}
	testPool.Exec(ctx, `UPDATE agent_task_queue SET status='completed',completed_at=clock_timestamp() WHERE issue_id=$1`, c.issueID)
	if _, err := testHandler.TaskService.EnqueueTaskForMention(ctx, issue, parseUUID(agentID), pgtype.UUID{}, service.OriginNamed); err != nil {
		t.Fatalf("a person naming the agent was refused by the budget: %v", err)
	}
}

func TestWorkflowRunRulesPersistAndPreserve(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	wf := createTestWorkflowSteps(t, "Rules "+workflowTestSuffix(), statusSteps("backlog", "in_progress", "blocked"))
	if wf.MaxRunsPerIssue != nil || !wf.IncludeChildPRs {
		t.Fatalf("new workflow rules = %v/%v, want default (nil/true)", wf.MaxRunsPerIssue, wf.IncludeChildPRs)
	}
	update := func(body map[string]any) IssueWorkflowResponse {
		t.Helper()
		var out IssueWorkflowResponse
		req := withURLParam(workflowEditRequest("PUT", "/api/issue-workflows/"+wf.ID, body), "id", wf.ID)
		req.Header.Set("X-Actor-Source", "interactive_jwt")
		testutil.Call(t, testHandler.UpdateIssueWorkflow, req).Want(http.StatusOK).JSON(&out)
		return out
	}
	got := update(map[string]any{"max_runs_per_issue": 7, "include_child_prs": false})
	if got.MaxRunsPerIssue == nil || *got.MaxRunsPerIssue != 7 || got.IncludeChildPRs {
		t.Fatalf("after set: %v/%v, want 7/false", got.MaxRunsPerIssue, got.IncludeChildPRs)
	}
	got = update(map[string]any{"name": "Renamed " + workflowTestSuffix()})
	if got.MaxRunsPerIssue == nil || *got.MaxRunsPerIssue != 7 || got.IncludeChildPRs {
		t.Fatalf("an update without rule fields changed them: %v/%v", got.MaxRunsPerIssue, got.IncludeChildPRs)
	}
	got = update(map[string]any{"max_runs_per_issue": 0})
	if got.MaxRunsPerIssue != nil {
		t.Fatalf("0 should clear to the default, got %v", *got.MaxRunsPerIssue)
	}
	req := withURLParam(workflowRequest("PUT", "/api/issue-workflows/"+wf.ID, map[string]any{"max_runs_per_issue": 1001}), "id", wf.ID)
	testutil.Call(t, testHandler.UpdateIssueWorkflow, req).Want(http.StatusBadRequest)
}

// CHE-3257: in_review sends a PR-caused required red back to in_progress, parks
// an infra or flaky red in blocked, and leaves a red on non-required checks or
// of unknown cause where it is (the edge timeout parks it).
func TestEdgesChecksRedSplitsPRCausedFromInfra(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	cases := []struct {
		name  string
		runs  [][2]any // name, red_cause (nil = unknown)
		want  string
		prNum int32
	}{
		{"required red the PR caused", [][2]any{{"backend-tests", "pr"}}, "in_progress", 325701},
		{"required red also red on base or flaky", [][2]any{{"backend-tests", "infra"}}, "blocked", 325702},
		{"only a non-required check is red", [][2]any{{"docs-preview", "optional"}}, "in_review", 325703},
		{"one PR-caused red among infra reds", [][2]any{{"backend-tests", "infra"}, {"lint", "pr"}}, "in_progress", 325704},
		{"cause could not be read", [][2]any{{"backend-tests", nil}}, "in_review", 325705},
		{"unknown cause next to infra stays put", [][2]any{{"backend-tests", "infra"}, {"lint", nil}}, "in_review", 325706},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installationID := int64(3257000 + tc.prNum)
			c := newEdgeCase(t, installationID, []map[string]any{
				{"status_key": "in_progress"},
				{"status_key": "in_review", "edges": []map[string]any{
					{"to": "in_progress", "guard": "pr.checks_red", "timeout": "72h", "on_timeout": "blocked"},
					{"to": "blocked", "guard": "pr.checks_infra_red", "timeout": "72h", "on_timeout": "blocked"},
				}},
				{"status_key": "blocked"},
			})
			linkedPRForWakeup(t, c.fx, installationID, tc.prNum, "edge-r")
			ctx := context.Background()
			if _, err := testPool.Exec(ctx, `UPDATE github_pull_request SET checks_rollup_state='FAILURE', snapshot_head_sha=head_sha WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, tc.prNum); err != nil {
				t.Fatal(err)
			}
			for i, r := range tc.runs {
				if _, err := testPool.Exec(ctx, `INSERT INTO github_pull_request_check_run (pr_id, head_sha, ordinal, name, status, conclusion, red_cause)
					SELECT id, head_sha, $3, $4, 'completed', 'failure', $5 FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2`,
					testWorkspaceID, tc.prNum, i, r[0], r[1]); err != nil {
					t.Fatal(err)
				}
			}
			c.enter(t, "in_review")
			tickEdges(t)
			if got := c.status(t); got != tc.want {
				t.Fatalf("issue is %s, want %s", got, tc.want)
			}
		})
	}
}

// CHE-3257: red on the head moves in_review to in_progress; when the same head
// then comes back green on a rerun (the snapshot marks the check flaky), the
// in_progress edge parks the issue in blocked.
func TestEdgesGreenRerunOfRedHeadParksTheIssueInBlocked(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const prNum, installationID = int32(325707), int64(3257000 + 325707)
	c := newEdgeCase(t, installationID, []map[string]any{
		{"status_key": "in_progress", "edges": []map[string]any{
			{"to": "blocked", "guard": "pr.checks_flaky", "timeout": "72h", "on_timeout": "blocked"},
		}},
		{"status_key": "in_review", "edges": []map[string]any{
			{"to": "in_progress", "guard": "pr.checks_red", "timeout": "72h", "on_timeout": "blocked"},
		}},
		{"status_key": "blocked"},
	})
	linkedPRForWakeup(t, c.fx, installationID, prNum, "edge-r")
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := testPool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE github_pull_request SET checks_rollup_state='FAILURE', snapshot_head_sha=head_sha WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum)
	exec(`INSERT INTO github_pull_request_check_run (pr_id, head_sha, ordinal, name, status, conclusion, red_cause)
		SELECT id, head_sha, 0, 'backend-tests', 'completed', 'failure', 'pr' FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum)
	c.enter(t, "in_review")
	tickEdges(t)
	if got := c.status(t); got != "in_progress" {
		t.Fatalf("red head: issue is %s, want in_progress", got)
	}
	due := func() {
		exec(`UPDATE issue_wakeup SET next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
	}
	due()
	tickEdges(t)
	if got := c.status(t); got != "in_progress" {
		t.Fatalf("still red: issue is %s, want in_progress", got)
	}
	exec(`UPDATE github_pull_request SET checks_rollup_state='SUCCESS' WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum)
	exec(`UPDATE github_pull_request_check_run SET conclusion='success', red_cause='flaky' WHERE pr_id IN (SELECT id FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2)`, testWorkspaceID, prNum)
	due()
	tickEdges(t)
	if got := c.status(t); got != "blocked" {
		t.Fatalf("green rerun of the red head: issue is %s, want blocked", got)
	}
}

// The default workflow keeps a parent in in_progress while a sub-issue is open
// (CHE-6466), so the edge watcher must hold pr.checks_green for the parent
// until every direct child is done or closed, and must not spend the head.
func TestEdgesGreenEdgeWaitsForOpenChildren(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for i, tc := range []struct {
		name  string
		child string
		want  string
	}{
		{"open child", "backlog", "in_progress"},
		{"in progress child", "in_progress", "in_progress"},
		{"done child", "done", "in_review"},
		{"cancelled child", "cancelled", "in_review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installationID := int64(6466000 + i)
			c := newEdgeCase(t, installationID, []map[string]any{
				{"status_key": "backlog"},
				{"status_key": "in_progress", "edges": []map[string]any{
					{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h", "on_timeout": "todo"},
				}},
				{"status_key": "in_review"},
				{"status_key": "todo"},
				{"status_key": "blocked"},
			})
			linkedPRForWakeup(t, c.fx, installationID, int32(646600+i), "edge-kids")
			testPool.Exec(context.Background(), `UPDATE github_pull_request SET checks_rollup_state='SUCCESS', snapshot_head_sha=head_sha WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, 646600+i)
			if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status=$2 WHERE id=$1`, c.fx.child.ID, tc.child); err != nil {
				t.Fatal(err)
			}
			c.enter(t, "in_progress")
			tickEdges(t)
			if got := c.status(t); got != tc.want {
				t.Fatalf("green head with a %s child left the parent at %s, want %s", tc.child, got, tc.want)
			}
			if tc.want == "in_progress" {
				// The held head stays unclaimed: once the child closes, the
				// next poll moves the parent.
				if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, c.fx.child.ID); err != nil {
					t.Fatal(err)
				}
				testPool.Exec(context.Background(), `UPDATE issue_wakeup SET next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, c.issueID)
				tickEdges(t)
				if got := c.status(t); got != "in_review" {
					t.Fatalf("after the child closed the parent is at %s, want in_review", got)
				}
			}
		})
	}
}

// CHE-11289: a same-head CI rerun leaves head_sha unchanged while github_pull_request
// still holds the pre-rerun FAILURE snapshot. When snapshot_fetched_at is older
// than prSnapshotStaleThreshold (30m), older than pr_updated_at, or the
// installation's snapshot refresher is rate-paused, HeadFresh must be false so
// workflow_edges holds in_review instead of reverting to in_progress.
func TestEdgesChecksRedSuppressedWhenSnapshotStaleOrRatePaused(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	steps := []map[string]any{
		{"status_key": "in_progress"},
		{"status_key": "in_review", "edges": []map[string]any{
			{"to": "in_progress", "guard": "pr.checks_red", "timeout": "72h", "on_timeout": "blocked"},
			{"to": "blocked", "guard": "pr.checks_infra_red", "timeout": "72h", "on_timeout": "blocked"},
		}},
		{"status_key": "blocked"},
	}

	cases := []struct {
		name      string
		prNum     int32
		checkSQL  bool
		ratePause bool
		setupSQL  string
	}{
		{
			name:     "snapshot_fetched_at older than prSnapshotStaleThreshold",
			prNum:    1128901,
			checkSQL: true,
			setupSQL: `UPDATE github_pull_request
				SET checks_rollup_state='FAILURE',
				    snapshot_head_sha=head_sha,
				    pr_updated_at=clock_timestamp() - interval '35 minutes',
				    snapshot_fetched_at=clock_timestamp() - interval '31 minutes'
				WHERE workspace_id=$1 AND pr_number=$2`,
		},
		{
			name:     "snapshot_fetched_at older than pr_updated_at",
			prNum:    1128902,
			checkSQL: true,
			setupSQL: `UPDATE github_pull_request
				SET checks_rollup_state='FAILURE',
				    snapshot_head_sha=head_sha,
				    pr_updated_at=clock_timestamp() - interval '1 minute',
				    snapshot_fetched_at=clock_timestamp() - interval '2 minutes'
				WHERE workspace_id=$1 AND pr_number=$2`,
		},
		{
			name:      "installation refresh rate-paused",
			prNum:     1128903,
			checkSQL:  false,
			ratePause: true,
			setupSQL: `UPDATE github_pull_request
				SET checks_rollup_state='FAILURE',
				    snapshot_head_sha=head_sha,
				    pr_updated_at=clock_timestamp() - interval '5 minutes',
				    snapshot_fetched_at=clock_timestamp()
				WHERE workspace_id=$1 AND pr_number=$2`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installationID := int64(11289000 + tc.prNum)
			c := newEdgeCase(t, installationID, steps)
			linkedPRForWakeup(t, c.fx, installationID, tc.prNum, "che11289-head")
			ctx := context.Background()
			if _, err := testPool.Exec(ctx, tc.setupSQL, testWorkspaceID, tc.prNum); err != nil {
				t.Fatal(err)
			}
			if _, err := testPool.Exec(ctx, `INSERT INTO github_pull_request_check_run (pr_id, head_sha, ordinal, name, status, conclusion, red_cause)
				SELECT id, head_sha, 0, 'frontend-views-test (2/2)', 'completed', 'failure', 'pr'
				FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, tc.prNum); err != nil {
				t.Fatal(err)
			}

			if tc.ratePause {
				manager := ghsnapshot.NewManager(nil, nil, nil, nil)
				manager.ExtendRateLimit(installationID, 30*time.Minute)
				prev := testHandler.PRRefresh
				testHandler.PRRefresh = manager
				t.Cleanup(func() { testHandler.PRRefresh = prev })
			}

			if tc.checkSQL {
				rows, err := testHandler.Queries.ListEdgePullRequests(ctx, []pgtype.UUID{parseUUID(c.fx.child.ID)})
				if err != nil {
					t.Fatalf("ListEdgePullRequests: %v", err)
				}
				if len(rows) != 1 || rows[0].HeadFresh {
					t.Fatalf("ListEdgePullRequests HeadFresh = %v (len=%d), want false", len(rows) == 1 && rows[0].HeadFresh, len(rows))
				}
			}

			issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(c.issueID))
			if err != nil {
				t.Fatal(err)
			}
			def, _, err := issueworkflow.ForIssue(ctx, testHandler.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			step, _ := def.Step("in_review")
			facts, err := testHandler.loadEdgeFacts(ctx, testHandler.Queries, issue, issueworkflow.FactEdges(step.Edges), def, time.Now(), nil)
			if err != nil {
				t.Fatalf("loadEdgeFacts: %v", err)
			}
			if len(facts.PRs) != 1 || facts.PRs[0].HeadFresh {
				t.Fatalf("loadEdgeFacts PR HeadFresh = %v (len=%d), want false", len(facts.PRs) == 1 && facts.PRs[0].HeadFresh, len(facts.PRs))
			}

			c.enter(t, "in_review")
			tickEdges(t)
			if got := c.status(t); got != "in_review" {
				t.Fatalf("stale/rate-paused FAILURE snapshot moved issue from in_review to %s, want in_review held", got)
			}
			if got := c.watches(t); got != 1 {
				t.Fatalf("watches = %d, want 1 kept while waiting for fresh snapshot", got)
			}
		})
	}
}

// CHE-11289: a current, unpaused snapshot on the current head keeps HeadFresh=true
// for both pr.checks_red and pr.checks_green, and a rate-limit pause on another
// installation does not suppress a fresh FAILURE on this installation.
func TestEdgesCurrentUnpausedSnapshotStaysHeadFresh(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	t.Run("fresh unpaused FAILURE moves in_review to in_progress", func(t *testing.T) {
		const prNum int32 = 1128904
		installationID := int64(11289000 + prNum)
		c := newEdgeCase(t, installationID, []map[string]any{
			{"status_key": "in_progress"},
			{"status_key": "in_review", "edges": []map[string]any{
				{"to": "in_progress", "guard": "pr.checks_red", "timeout": "72h", "on_timeout": "blocked"},
			}},
			{"status_key": "blocked"},
		})
		linkedPRForWakeup(t, c.fx, installationID, prNum, "che11289-fresh-red")
		if _, err := testPool.Exec(ctx, `UPDATE github_pull_request
			SET checks_rollup_state='FAILURE',
			    snapshot_head_sha=head_sha,
			    pr_updated_at=clock_timestamp() - interval '5 minutes',
			    snapshot_fetched_at=clock_timestamp()
			WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum); err != nil {
			t.Fatal(err)
		}
		if _, err := testPool.Exec(ctx, `INSERT INTO github_pull_request_check_run (pr_id, head_sha, ordinal, name, status, conclusion, red_cause)
			SELECT id, head_sha, 0, 'backend-tests', 'completed', 'failure', 'pr'
			FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum); err != nil {
			t.Fatal(err)
		}

		manager := ghsnapshot.NewManager(nil, nil, nil, nil)
		manager.ExtendRateLimit(installationID+999, 30*time.Minute)
		prev := testHandler.PRRefresh
		testHandler.PRRefresh = manager
		t.Cleanup(func() { testHandler.PRRefresh = prev })

		rows, err := testHandler.Queries.ListEdgePullRequests(ctx, []pgtype.UUID{parseUUID(c.fx.child.ID)})
		if err != nil {
			t.Fatalf("ListEdgePullRequests: %v", err)
		}
		if len(rows) != 1 || !rows[0].HeadFresh {
			t.Fatalf("ListEdgePullRequests HeadFresh = %v (len=%d), want true", len(rows) == 1 && rows[0].HeadFresh, len(rows))
		}

		c.enter(t, "in_review")
		tickEdges(t)
		if got := c.status(t); got != "in_progress" {
			t.Fatalf("fresh unpaused FAILURE left issue at %s, want in_progress", got)
		}
	})

	t.Run("fresh unpaused SUCCESS and decided older SUCCESS keep HeadFresh true for pr.checks_green", func(t *testing.T) {
		for i, age := range []string{"0 minutes", "45 minutes"} {
			prNum := int32(1128905 + i)
			installationID := int64(11289000 + int(prNum))
			c := newEdgeCase(t, installationID, []map[string]any{
				{"status_key": "backlog"},
				{"status_key": "in_progress", "edges": []map[string]any{
					{"to": "in_review", "guard": "pr.checks_green", "timeout": "72h", "on_timeout": "blocked"},
				}},
				{"status_key": "in_review"},
				{"status_key": "blocked"},
			})
			linkedPRForWakeup(t, c.fx, installationID, prNum, "che11289-fresh-green")
			if _, err := testPool.Exec(ctx, `UPDATE github_pull_request
				SET checks_rollup_state='SUCCESS',
				    snapshot_head_sha=head_sha,
				    pr_updated_at=clock_timestamp() - interval '1 minute',
				    snapshot_fetched_at=clock_timestamp() - $3::interval
				WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum, age); err != nil {
				t.Fatal(err)
			}
			if _, err := testPool.Exec(ctx, `UPDATE issue SET status='done' WHERE id=$1`, c.fx.child.ID); err != nil {
				t.Fatal(err)
			}

			rows, err := testHandler.Queries.ListEdgePullRequests(ctx, []pgtype.UUID{parseUUID(c.fx.child.ID)})
			if err != nil {
				t.Fatalf("ListEdgePullRequests (%s): %v", age, err)
			}
			if len(rows) != 1 || !rows[0].HeadFresh {
				t.Fatalf("ListEdgePullRequests (%s) HeadFresh = %v, want true", age, len(rows) == 1 && rows[0].HeadFresh)
			}

			c.enter(t, "in_progress")
			tickEdges(t)
			if got := c.status(t); got != "in_review" {
				t.Fatalf("SUCCESS snapshot (%s) left issue at %s, want in_review", age, got)
			}
		}
	})
}
