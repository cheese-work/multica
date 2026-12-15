package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-2398, CHE-5245: a step with a pr.merged edge no longer stands the PR
// merge decision down; the decision hands off to the target step itself, so the
// edge is only a bridge (pr_merge_bridge_che5245_test.go).

// prMergeIssueInReview is an issue with a linked PR sitting in_review in a
// project on a workflow whose merged step hands off to an agent.
func prMergeIssueInReview(t *testing.T, steps []map[string]any, installationID int64) (issueID, identifier, agentID string) {
	t.Helper()
	seedTestCatalog(t)
	createTestCustomStatus(t, "merged", "started")
	agentID = seededReadyAgentID(t)
	wf := createTestWorkflowSteps(t, "Merge edge "+workflowTestSuffix(), steps)
	setWorkflowHandoff(t, wf.ID, "merged", handToAgent(agentID, "Verify landing.")).Want(http.StatusOK)
	projectID := createWorkflowTestProject(t, "Merge edge project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	issue := prAutoCompleteTestIssue(t, "merge edge", installationID)
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET project_id=$2, status='in_review', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, issue.ID, projectID); err != nil {
		t.Fatal(err)
	}
	return issue.ID, issue.Identifier, agentID
}

// A step without a pr.merged edge still auto-completes as before.
func TestPRAutoCompleteStillMovesStepWithoutPRMergedEdge(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 2398002
	secret := "che2398-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	steps := []map[string]any{
		{"status_key": "backlog"}, {"status_key": "todo"}, {"status_key": "in_progress"},
		{"status_key": "in_review"}, {"status_key": "merged"}, {"status_key": "blocked"},
	}
	issueID, identifier, _ := prMergeIssueInReview(t, steps, installationID)
	setWorkspacePRMergeStatusForTest(t, "merged")

	firePRWebhook(t, secret, installationID, 2, identifier+": work", "", "feat/che2398b", "merged")

	if got := issueStatusForTest(t, issueID); got != "merged" {
		t.Fatalf("status = %q, want merged", got)
	}
}

// CHE-5240: a PR merge that moves an issue into a workflow step with a handler
// hands the issue to that handler and starts its run, as the pr.merged edge
// did. A step without a handler, or no workflow step, keeps the upstream
// status-only write.

var prHandoffSteps = []map[string]any{
	{"status_key": "backlog"}, {"status_key": "todo"}, {"status_key": "in_progress"},
	{"status_key": "in_review"}, {"status_key": "merged"}, {"status_key": "blocked"},
}

// prHandoffIssue is an issue with a linked-by-title PR sitting in_review in a
// project on a workflow with prHandoffSteps. handler true hands the merged
// step to an agent. It returns the issue and that agent.
func prHandoffIssue(t *testing.T, installationID int64, handler bool) (issueID, identifier, agentID string) {
	t.Helper()
	seedTestCatalog(t)
	createTestCustomStatus(t, "merged", "started")
	agentID = seededReadyAgentID(t)
	wf := createTestWorkflowSteps(t, "PR handoff "+workflowTestSuffix(), prHandoffSteps)
	if handler {
		setWorkflowHandoff(t, wf.ID, "merged", handToAgent(agentID, "Verify landing.")).Want(http.StatusOK)
	}
	projectID := createWorkflowTestProject(t, "PR handoff project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	issue := prAutoCompleteTestIssue(t, "pr handoff", installationID)
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET project_id=$2, status='in_review', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, issue.ID, projectID); err != nil {
		t.Fatal(err)
	}
	return issue.ID, issue.Identifier, agentID
}

func wantHandedOff(t *testing.T, issueID, agentID string) {
	t.Helper()
	status, assigneeType, assigneeID := issueStatusAndAssignee(t, issueID)
	if status != "merged" || assigneeType != "agent" || assigneeID != agentID {
		t.Fatalf("status=%q assignee=%s/%s, want merged handed to agent %s", status, assigneeType, assigneeID, agentID)
	}
	if n := taskCountFor(t, issueID, agentID); n != 1 {
		t.Fatalf("handler runs = %d, want 1", n)
	}
}

func TestPRMergeHandsOffToStepHandler(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5240001
	secret := "che5240-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")

	firePRWebhook(t, secret, installationID, 1, identifier+": work", "", "feat/che5240", "merged")

	wantHandedOff(t, issueID, agentID)
	rows := statusRows(t, issueID)
	if len(rows) != 1 {
		t.Fatalf("status_changed rows = %d, want 1", len(rows))
	}
	trigger, _ := rows[0]["trigger"].(map[string]any)
	cause, _ := trigger["cause"].(map[string]any)
	if cause["kind"] != "pr_merged" {
		t.Fatalf("cause.kind = %v, want pr_merged", cause["kind"])
	}
	if rows[0]["pull_requests"] != "#1" || rows[0]["source"] != "pr_automation" {
		t.Fatalf("timeline details = %v, want pull_requests #1 from pr_automation", rows[0])
	}
	want := []any{map[string]any{"repo_owner": "acme", "repo_name": "widget", "pr_number": float64(1), "merge_commit_sha": "merge1"}}
	got, _ := json.Marshal(cause["prs"])
	wantJSON, _ := json.Marshal(want)
	if string(got) != string(wantJSON) {
		t.Fatalf("cause.prs = %s, want %s", got, wantJSON)
	}
}

// A step with no handler keeps the upstream write: the status moves, nobody is
// assigned and no run starts. The history row still carries the PR refs.
func TestPRMergeIntoStepWithoutHandlerStartsNoRun(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5240002
	secret := "che5240-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, false)
	setWorkspacePRMergeStatusForTest(t, "merged")

	firePRWebhook(t, secret, installationID, 2, identifier+": work", "", "feat/che5240b", "merged")

	status, assigneeType, _ := issueStatusAndAssignee(t, issueID)
	if status != "merged" || assigneeType != "" {
		t.Fatalf("status=%q assignee type=%q, want merged and unassigned", status, assigneeType)
	}
	if n := taskCountFor(t, issueID, agentID); n != 0 {
		t.Fatalf("runs = %d, want 0", n)
	}
	rows := statusRows(t, issueID)
	trigger, _ := rows[0]["trigger"].(map[string]any)
	cause, _ := trigger["cause"].(map[string]any)
	prs, _ := cause["prs"].([]any)
	if len(rows) != 1 || cause["kind"] != "pr_merged" || len(prs) != 1 {
		t.Fatalf("rows=%d cause=%v, want one pr_merged row with one PR ref", len(rows), cause)
	}
}

// The workflow check follows the issue's own workflow, not its project's.
func TestPRMergeUsesIssueLevelWorkflow(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	secret := "che5240-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)

	t.Run("issue workflow without the target writes nothing", func(t *testing.T) {
		const installationID int64 = 5240003
		issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
		narrow := createTestWorkflow(t, "No merged step "+workflowTestSuffix(), "in_review")
		if _, err := testPool.Exec(context.Background(), `UPDATE issue SET workflow_id=$2 WHERE id=$1`, issueID, narrow.ID); err != nil {
			t.Fatal(err)
		}
		setWorkspacePRMergeStatusForTest(t, "merged")

		firePRWebhook(t, secret, installationID, 3, identifier+": work", "", "feat/che5240c", "merged")

		if got := issueStatusForTest(t, issueID); got != "in_review" {
			t.Fatalf("status = %q, want in_review: the issue's workflow has no merged step", got)
		}
		if n := taskCountFor(t, issueID, agentID); n != 0 {
			t.Fatalf("runs = %d, want 0", n)
		}
		if n := len(statusRows(t, issueID)); n != 0 {
			t.Fatalf("status_changed rows = %d, want 0", n)
		}
	})

	t.Run("issue workflow handler wins over the project's", func(t *testing.T) {
		const installationID int64 = 5240004
		issueID, identifier, agentID := prHandoffIssue(t, installationID, false)
		own := createTestWorkflowSteps(t, "Own handler "+workflowTestSuffix(), prHandoffSteps)
		setWorkflowHandoff(t, own.ID, "merged", handToAgent(agentID, "Verify landing.")).Want(http.StatusOK)
		if _, err := testPool.Exec(context.Background(), `UPDATE issue SET workflow_id=$2 WHERE id=$1`, issueID, own.ID); err != nil {
			t.Fatal(err)
		}
		setWorkspacePRMergeStatusForTest(t, "merged")

		firePRWebhook(t, secret, installationID, 4, identifier+": work", "", "feat/che5240d", "merged")

		wantHandedOff(t, issueID, agentID)
	})
}

// Two merges deciding at once move the issue once and start one run.
func TestPRMergeHandoffConcurrentMergesMoveOnce(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5240005
	secret := "che5240-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	// Merged PR, linked by title; the webhook's own decision runs once, then
	// two more decisions race.
	firePRWebhook(t, secret, installationID, 5, identifier+": work", "", "feat/che5240e", "opened")
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET state='merged' WHERE workspace_id=$1`, testWorkspaceID); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = testHandler.autoCompleteIssue(context.Background(), parseUUID(testWorkspaceID), parseUUID(issueID), nil)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("autoCompleteIssue: %v", err)
		}
	}

	wantHandedOff(t, issueID, agentID)
	if n := len(statusRows(t, issueID)); n != 1 {
		t.Fatalf("status_changed rows = %d, want 1", n)
	}
}

// A PR linked between the decision and the write keeps the issue where it is,
// on the handoff path too.
func TestPRMergeHandoffPRLinkedDuringCompletionKeepsIssueOpen(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5240006
	secret := "che5240-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	firePRWebhook(t, secret, installationID, 6, identifier+": work", "", "feat/che5240f", "opened")
	original := testHandler.TxStarter
	t.Cleanup(func() { testHandler.TxStarter = original })
	testHandler.TxStarter = hookedTxStarter{base: original, hook: func() error {
		testHandler.TxStarter = original
		firePRWebhook(t, secret, installationID, 7, identifier+": more", "", "feat/che5240g", "opened")
		return nil
	}}

	firePRWebhook(t, secret, installationID, 6, identifier+": work", "", "feat/che5240f", "merged")

	if n := linkedPRCountForTest(t, issueID); n != 2 {
		t.Fatalf("want 2 linked PRs, got %d", n)
	}
	if got := issueStatusForTest(t, issueID); got != "in_review" {
		t.Fatalf("status = %q, want in_review with an open linked PR", got)
	}
	if n := taskCountFor(t, issueID, agentID); n != 0 {
		t.Fatalf("runs = %d, want 0", n)
	}
}

// Unlinking the last open PR, and linking a merged one, re-run the decision
// and hand off.
func TestPRMergeHandoffAfterUnlinkAndLink(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	secret := "che5240-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)

	t.Run("unlink", func(t *testing.T) {
		const installationID int64 = 5240007
		issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
		setWorkspacePRMergeStatusForTest(t, "merged")
		firePRWebhook(t, secret, installationID, 8, identifier+": a", "", "feat/che5240h", "opened")
		firePRWebhook(t, secret, installationID, 9, identifier+": b", "", "feat/che5240i", "opened")
		firePRWebhook(t, secret, installationID, 8, identifier+": a", "", "feat/che5240h", "merged")
		if got := issueStatusForTest(t, issueID); got != "in_review" {
			t.Fatalf("status = %q, want in_review while PR 9 is open", got)
		}
		for _, pr := range listIssuePRsForTest(t, issueID).PullRequests {
			if pr.Number == 9 {
				unlinkPRForTest(t, issueID, pr.ID)
			}
		}
		wantHandedOff(t, issueID, agentID)
	})

	t.Run("link", func(t *testing.T) {
		const installationID int64 = 5240008
		issueID, _, agentID := prHandoffIssue(t, installationID, true)
		setWorkspacePRMergeStatusForTest(t, "merged")
		firePRWebhook(t, secret, installationID, 10, "Unrelated refactor", "", "refactor/che5240", "merged")
		req := withURLParam(newRequest("POST", "/api/issues/"+issueID+"/pull-requests", map[string]any{"url": "https://github.com/acme/widget/pull/10"}), "id", issueID)
		testutil.Call(t, testHandler.LinkIssuePullRequest, req).Want(http.StatusOK)
		wantHandedOff(t, issueID, agentID)
	})
}

// A merge on a self-hosted forge moves the issue and hands off the same way.
func TestPRMergeHandoffFromVCSWebhook(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	ctx := context.Background()
	box := withVCSBox(t)
	connID := seedVCSConnection(t, ctx, box, "forgejo", "https://forgejo.test")
	issueID, identifier, agentID := prHandoffIssue(t, 5240009, true)
	t.Cleanup(func() { cleanupVCS(ctx, issueID) })
	setWorkspacePRMergeStatusForTest(t, "merged")

	fire := func(action, state string, merged bool) {
		raw, _ := json.Marshal(map[string]any{
			"action": action,
			"pull_request": map[string]any{
				"number": 11, "html_url": "https://forgejo.test/acme/widget/pulls/11",
				"title": identifier + ": work", "body": "", "state": state, "merged": merged,
				"created_at": "2026-05-01T00:00:00Z", "updated_at": "2026-05-02T00:00:00Z",
				"merged_at": "2026-05-02T00:00:00Z",
				"head":      map[string]any{"ref": "feat/che5240", "sha": "def"},
				"user":      map[string]any{"username": "octo"},
			},
			"repository": map[string]any{"name": "widget", "owner": map[string]any{"username": "acme"}},
		})
		w := httptest.NewRecorder()
		testHandler.HandleVCSWebhook(w, vcsWebhookReq(connID, map[string]string{
			"X-Gitea-Event": "pull_request", "X-Gitea-Signature": giteaSig(raw),
		}, raw))
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s event: %d %s", action, w.Code, w.Body.String())
		}
	}
	fire("opened", "open", false)
	fire("closed", "closed", true)

	wantHandedOff(t, issueID, agentID)
}

// CHE-5242: a workflow with include_child_prs counts the direct children's PRs
// in the PR merge rule, with the edge's rule (one merged, none open or draft, a
// closed-unmerged PR does not block, children status ignored). Without it the
// issue's own links decide and every child must be done or cancelled. A child
// PR event and a child reaching a terminal status re-run the parent's decision.

var prChildSteps = append(append([]map[string]any{}, prHandoffSteps...), map[string]any{"status_key": "done"})

type prChildCase struct {
	parentID, parentIdentifier string
	childIDs, childIdentifiers [2]string
	agentID                    string
	secret                     string
}

// newPRChildCase is a parent sitting in_review with two in_progress children,
// all in one project whose workflow lists the merged step. include sets the
// workflow's include_child_prs; handler hands the merged step to an agent.
func newPRChildCase(t *testing.T, installationID int64, include, handler bool) prChildCase {
	t.Helper()
	c := prChildCase{secret: "che5242-secret"}
	t.Setenv("GITHUB_WEBHOOK_SECRET", c.secret)
	seedTestCatalog(t)
	createTestCustomStatus(t, "merged", "started")
	c.agentID = seededReadyAgentID(t)
	wf := createTestWorkflowSteps(t, "PR children "+workflowTestSuffix(), prChildSteps)
	if handler {
		setWorkflowHandoff(t, wf.ID, "merged", handToAgent(c.agentID, "Verify landing.")).Want(http.StatusOK)
	}
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE issue_workflow SET include_child_prs=$2 WHERE id=$1`, wf.ID, include); err != nil {
		t.Fatal(err)
	}
	projectID := createWorkflowTestProject(t, "PR children project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	parent := prAutoCompleteTestIssue(t, "pr children parent", installationID)
	c.parentID, c.parentIdentifier = parent.ID, parent.Identifier
	if _, err := testPool.Exec(ctx,
		`UPDATE issue SET project_id=$2, status='in_review', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, parent.ID, projectID); err != nil {
		t.Fatal(err)
	}
	for i := range c.childIDs {
		child := createChildIssue(t, "pr child", "in_progress", parent.ID)
		c.childIDs[i], c.childIdentifiers[i] = child.ID, child.Identifier
		t.Cleanup(func() {
			bg := context.Background()
			testPool.Exec(bg, `DELETE FROM issue_pull_request WHERE issue_id = $1`, child.ID)
			testPool.Exec(bg, `DELETE FROM activity_log WHERE issue_id = $1`, child.ID)
			testPool.Exec(bg, `DELETE FROM agent_task_queue WHERE issue_id = $1`, child.ID)
			testPool.Exec(bg, `DELETE FROM issue WHERE id = $1`, child.ID)
		})
		if _, err := testPool.Exec(ctx, `UPDATE issue SET project_id=$2 WHERE id=$1`, child.ID, projectID); err != nil {
			t.Fatal(err)
		}
	}
	setWorkspacePRMergeStatusForTest(t, "merged")
	return c
}

// pr fires a webhook for a PR titled with child i's identifier.
func (c prChildCase) pr(t *testing.T, installationID int64, i int, number int32, lifecycle string) {
	t.Helper()
	firePRWebhook(t, c.secret, installationID, number, c.childIdentifiers[i]+": work", "", "feat/che5242-"+c.childIdentifiers[i], lifecycle)
}

func (c prChildCase) parentStatus(t *testing.T) string { return issueStatusForTest(t, c.parentID) }

func (c prChildCase) childDone(t *testing.T, i int) {
	t.Helper()
	req := withURLParam(newRequest("PATCH", "/api/issues/"+c.childIDs[i], map[string]any{"status": "done"}), "id", c.childIDs[i])
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
}

func TestPRMergeIncludeChildPRsMovesParentOnLastChildMerge(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5242001
	c := newPRChildCase(t, installationID, true, true)

	c.pr(t, installationID, 0, 11, "opened")
	c.pr(t, installationID, 1, 12, "opened")
	c.pr(t, installationID, 0, 11, "merged")
	if got := c.parentStatus(t); got != "in_review" {
		t.Fatalf("parent = %q with child PR #12 still open, want in_review", got)
	}
	c.pr(t, installationID, 1, 12, "merged")

	wantHandedOff(t, c.parentID, c.agentID)
	if n := len(statusRows(t, c.parentID)); n != 1 {
		t.Fatalf("parent status_changed rows = %d, want 1", n)
	}
}

// The edge's rule: a closed-unmerged PR does not block beside a merged one, and
// the children's own status is ignored (both children are still in a started
// status or moved to merged, never done).
func TestPRMergeIncludeChildPRsClosedUnmergedDoesNotBlock(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5242002
	c := newPRChildCase(t, installationID, true, false)

	c.pr(t, installationID, 0, 21, "opened")
	c.pr(t, installationID, 1, 22, "opened")
	c.pr(t, installationID, 0, 21, "closed")
	c.pr(t, installationID, 1, 22, "merged")

	if got := c.parentStatus(t); got != "merged" {
		t.Fatalf("parent = %q, want merged: one merged child PR and none open", got)
	}
}

// Without include_child_prs the issue's own PRs decide, and every child must be
// done or cancelled. The last child reaching done moves the parent with no new
// GitHub event.
// The last event is a close that changes no link: the persisted links of the
// closed PR still owe the parent its decision (CHE-5244).
func TestPRMergeIncludeChildPRsClosedUnmergedLastMovesParent(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5244001
	c := newPRChildCase(t, installationID, true, false)

	c.pr(t, installationID, 0, 31, "opened")
	c.pr(t, installationID, 1, 32, "opened")
	c.pr(t, installationID, 1, 32, "merged")
	if got := c.parentStatus(t); got == "merged" {
		t.Fatalf("parent = %q before the other child PR settled", got)
	}
	c.pr(t, installationID, 0, 31, "closed")

	if got := c.parentStatus(t); got != "merged" {
		t.Fatalf("parent = %q, want merged: one merged child PR and none open", got)
	}
}

func TestPRMergeOwnPRsWaitForChildrenThenMoveOnChildTerminal(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5242003
	c := newPRChildCase(t, installationID, false, false)

	firePRWebhook(t, c.secret, installationID, 31, c.parentIdentifier+": work", "", "feat/che5242-own", "merged")
	if got := c.parentStatus(t); got != "in_review" {
		t.Fatalf("parent = %q with open children, want in_review", got)
	}
	c.childDone(t, 0)
	if got := c.parentStatus(t); got != "in_review" {
		t.Fatalf("parent = %q with one child left, want in_review", got)
	}
	c.childDone(t, 1)
	if got := c.parentStatus(t); got != "merged" {
		t.Fatalf("parent = %q after the last child is done, want merged", got)
	}
	if n := len(statusRows(t, c.parentID)); n != 1 {
		t.Fatalf("parent status_changed rows = %d, want 1", n)
	}
}

// With include_child_prs a child reaching a terminal status re-runs the
// parent's decision. The PRs are merged in the database without an event, so
// only the terminal status can trigger the move.
func TestPRMergeIncludeChildPRsRerunsOnChildTerminal(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5242004
	c := newPRChildCase(t, installationID, true, false)

	c.pr(t, installationID, 0, 41, "opened")
	if _, err := testPool.Exec(context.Background(),
		`UPDATE github_pull_request SET state='merged' WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id=$1)`, c.childIDs[0]); err != nil {
		t.Fatal(err)
	}
	if got := c.parentStatus(t); got != "in_review" {
		t.Fatalf("parent = %q before any event, want in_review", got)
	}
	c.childDone(t, 0)

	if got := c.parentStatus(t); got != "merged" {
		t.Fatalf("parent = %q after a child reached done, want merged", got)
	}
	if n := len(statusRows(t, c.parentID)); n != 1 {
		t.Fatalf("parent status_changed rows = %d, want 1", n)
	}
}

// CHE-5241: a PR merge that hands the issue to a step handler settles the
// merge's wake with the handler's run: one run per merge. The wake's receipt is
// reserved to the inserted run (ReserveWakeupReceipts) and counts as handled
// once that run starts; a run that ends unstarted gives it back.

type prMergeReceipt struct {
	Key       string
	TaskID    string
	Processed bool
}

func prMergeReceipts(t *testing.T, issueID string) []prMergeReceipt {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `
		SELECT r.event_key, COALESCE(r.task_id::text, ''), r.processed_at IS NOT NULL
		FROM issue_wakeup_receipt r JOIN issue_wakeup w ON w.id = r.wakeup_id
		WHERE w.issue_id = $1 AND w.system_rule = 'pr_merged' ORDER BY r.event_key`, issueID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []prMergeReceipt
	for rows.Next() {
		var r prMergeReceipt
		if err := rows.Scan(&r.Key, &r.TaskID, &r.Processed); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func prMergeReceiptFor(t *testing.T, issueID string, number int) prMergeReceipt {
	t.Helper()
	key := "github:acme/widget#" + itoa(number)
	for _, r := range prMergeReceipts(t, issueID) {
		if r.Key == key {
			return r
		}
	}
	t.Fatalf("no %s receipt on issue %s; have %+v", key, issueID, prMergeReceipts(t, issueID))
	return prMergeReceipt{}
}

func issueTaskIDs(t *testing.T, issueID string) []string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 ORDER BY created_at, id`, issueID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func prMergeWakeRuns(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND context->>'wakeup_system' = 'pr_merged'`, issueID)
}

// finishRun starts a queued run and completes it, as a daemon would.
func finishRun(t *testing.T, taskID string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', dispatched_at=COALESCE(dispatched_at, now()), started_at=COALESCE(started_at, now()), completed_at=now() WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
}

// dispatchMergeWake runs the issue's pr_merged rule once, as a scheduler pass.
func dispatchMergeWake(t *testing.T, issueID string) {
	t.Helper()
	var id pgtype.UUID
	if err := testPool.QueryRow(context.Background(), `SELECT id FROM issue_wakeup WHERE issue_id = $1 AND system_rule = 'pr_merged'`, issueID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	wakeup := service.IssueWakeupService{Tasks: testHandler.TaskService}
	if err := wakeup.DispatchRule(context.Background(), parseUUID(testWorkspaceID), id); err != nil {
		t.Fatalf("dispatch pr_merged rule: %v", err)
	}
}

// triggerMergeWake delivers the merge wake for PR number, as the webhook does.
func triggerMergeWake(t *testing.T, issueID string, number int) {
	t.Helper()
	wakeup := service.IssueWakeupService{Tasks: testHandler.TaskService}
	err := wakeup.TriggerPullRequestWakeup(context.Background(), parseUUID(issueID), service.PullRequestWakeupInput{
		Rule: service.SystemRulePRMerged, RepoOwner: "acme", RepoName: "widget", Number: int32(number),
		URL: "https://github.com/acme/widget/pull/" + itoa(number), MergeCommit: "merge" + itoa(number),
	})
	if err != nil {
		t.Fatalf("TriggerPullRequestWakeup: %v", err)
	}
}

// busyWithCurrentRun gives the issue an agent that is running now, so a wake
// defers behind that run instead of starting its own.
func busyWithCurrentRun(t *testing.T, issueID, agentID string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `UPDATE issue SET assignee_type='agent', assignee_id=$2 WHERE id=$1`, issueID, agentID); err != nil {
		t.Fatal(err)
	}
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	task, err := testHandler.TaskService.EnqueueTaskForIssue(ctx, issue)
	if err != nil {
		t.Fatalf("enqueue current run: %v", err)
	}
	id := uuidToString(task.ID)
	if _, err := testPool.Exec(ctx, `UPDATE agent_task_queue SET status='running', dispatched_at=now(), started_at=now() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func prMergeOpenChild(t *testing.T, parentID string) string {
	t.Helper()
	// An open child blocks the parent by status only when the workflow does not
	// count the children's PRs (include_child_prs, default true).
	if _, err := testPool.Exec(context.Background(), `UPDATE issue_workflow SET include_child_prs = false
		WHERE id = (SELECT p.workflow_id FROM issue i JOIN project p ON p.id = i.project_id WHERE i.id = $1)`, parentID); err != nil {
		t.Fatal(err)
	}
	req := newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title": "open child", "status": "todo", "parent_issue_id": parentID,
	})
	w := testutil.Call(t, testHandler.CreateIssue, req).Want(http.StatusCreated)
	var child IssueResponse
	if err := json.NewDecoder(w.Body).Decode(&child); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, child.ID) })
	return child.ID
}

func prMergeAutoComplete(t *testing.T, issueID string) {
	t.Helper()
	if err := testHandler.autoCompleteIssue(context.Background(), parseUUID(testWorkspaceID), parseUUID(issueID), nil); err != nil {
		t.Fatalf("autoCompleteIssue: %v", err)
	}
}

// Normal merge: the decision hands off before the wake. The handler's run
// takes the receipt; when it has run, the wake adds nothing.
func TestPRMergeHandoffSettlesTheWakeWithOneRun(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241001
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")

	firePRWebhook(t, secret, installationID, 1, identifier+": work", "", "feat/che5241a", "merged")

	wantHandedOff(t, issueID, agentID)
	tasks := issueTaskIDs(t, issueID)
	if r := prMergeReceiptFor(t, issueID, 1); r.TaskID != tasks[0] || r.Processed {
		t.Fatalf("receipt after the handoff = %+v, want pending and reserved to run %s", r, tasks[0])
	}

	finishRun(t, tasks[0])
	dispatchMergeWake(t, issueID)

	if got := issueTaskIDs(t, issueID); len(got) != 1 {
		t.Fatalf("runs after the wake = %v, want only the handler's run", got)
	}
	if r := prMergeReceiptFor(t, issueID, 1); r.TaskID != tasks[0] || !r.Processed {
		t.Fatalf("receipt after the wake = %+v, want processed with run %s", r, tasks[0])
	}
}

// A redelivery of the merge adds no receipt and no run.
func TestPRMergeRedeliveryAfterHandoffAddsNothing(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241002
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	firePRWebhook(t, secret, installationID, 2, identifier+": work", "", "feat/che5241b", "merged")
	wantHandedOff(t, issueID, agentID)

	firePRWebhook(t, secret, installationID, 2, identifier+": work", "", "feat/che5241b", "merged")
	triggerMergeWake(t, issueID, 2)

	if got := prMergeReceipts(t, issueID); len(got) != 1 {
		t.Fatalf("receipts after redelivery = %+v, want 1", got)
	}
	tasks := issueTaskIDs(t, issueID)
	finishRun(t, tasks[0])
	dispatchMergeWake(t, issueID)
	if got := issueTaskIDs(t, issueID); len(got) != 1 {
		t.Fatalf("runs after redelivery and wake = %v, want 1", got)
	}
}

// A child is open when the merge arrives: no handoff, and the wake captures
// its receipt while the current agent runs. When the last child is done the
// handoff reserves that receipt, so the wake adds no run after the handler's.
func TestPRMergeOpenChildThenHandoffReservesPendingReceipt(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241003
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	childID := prMergeOpenChild(t, issueID)
	current := busyWithCurrentRun(t, issueID, agentID)

	firePRWebhook(t, secret, installationID, 3, identifier+": work", "", "feat/che5241c", "merged")

	if status := issueStatusForTest(t, issueID); status != "in_review" {
		t.Fatalf("status = %q, want in_review while the child is open", status)
	}
	if r := prMergeReceiptFor(t, issueID, 3); r.TaskID != "" || r.Processed {
		t.Fatalf("receipt with the child open = %+v, want pending and free", r)
	}
	if n := prMergeWakeRuns(t, issueID); n != 0 {
		t.Fatalf("wake runs with the child open = %d, want 0 (deferred behind the current run)", n)
	}

	finishRun(t, current)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, childID); err != nil {
		t.Fatal(err)
	}
	prMergeAutoComplete(t, issueID)

	handler := issueTaskIDs(t, issueID)[1]
	if r := prMergeReceiptFor(t, issueID, 3); r.TaskID != handler || r.Processed {
		t.Fatalf("receipt after the handoff = %+v, want reserved to run %s", r, handler)
	}
	finishRun(t, handler)
	dispatchMergeWake(t, issueID)

	if got := issueTaskIDs(t, issueID); len(got) != 2 {
		t.Fatalf("runs = %v, want the current run and the handler's only", got)
	}
	if r := prMergeReceiptFor(t, issueID, 3); r.TaskID != handler || !r.Processed {
		t.Fatalf("receipt after the wake = %+v, want processed with run %s", r, handler)
	}
}

// The same sequence, but the handler's run is cancelled before it starts: the
// receipt goes back to the rule, which starts its own run once.
func TestPRMergeCancelledHandoffRunGivesTheReceiptBack(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241004
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	childID := prMergeOpenChild(t, issueID)
	current := busyWithCurrentRun(t, issueID, agentID)
	firePRWebhook(t, secret, installationID, 4, identifier+": work", "", "feat/che5241d", "merged")
	finishRun(t, current)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, childID); err != nil {
		t.Fatal(err)
	}
	prMergeAutoComplete(t, issueID)
	handler := issueTaskIDs(t, issueID)[1]
	if r := prMergeReceiptFor(t, issueID, 4); r.TaskID != handler {
		t.Fatalf("receipt = %+v, want reserved to run %s", r, handler)
	}

	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='cancelled', completed_at=now() WHERE id=$1`, handler); err != nil {
		t.Fatal(err)
	}
	dispatchMergeWake(t, issueID)

	if n := prMergeWakeRuns(t, issueID); n != 1 {
		t.Fatalf("wake runs after the cancelled handoff run = %d, want 1", n)
	}
	dispatchMergeWake(t, issueID)
	if n := prMergeWakeRuns(t, issueID); n != 1 {
		t.Fatalf("wake runs after a second pass = %d, want still 1", n)
	}
}

// Bridge catch-up: the wake's receipt is pending before the decision runs. The
// handoff reserves it and the issue gets one run.
func TestPRMergeCatchUpReservesExistingReceipt(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241005
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	firePRWebhook(t, secret, installationID, 5, identifier+": work", "", "feat/che5241e", "opened")
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET state='merged', merge_commit_sha='merge5' WHERE workspace_id=$1 AND pr_number=5`, testWorkspaceID); err != nil {
		t.Fatal(err)
	}
	current := busyWithCurrentRun(t, issueID, agentID)
	triggerMergeWake(t, issueID, 5)
	if r := prMergeReceiptFor(t, issueID, 5); r.TaskID != "" || r.Processed {
		t.Fatalf("receipt before the catch-up = %+v, want pending and free", r)
	}
	finishRun(t, current)

	prMergeAutoComplete(t, issueID)

	handler := issueTaskIDs(t, issueID)[1]
	if r := prMergeReceiptFor(t, issueID, 5); r.TaskID != handler || r.Processed {
		t.Fatalf("receipt after the catch-up = %+v, want reserved to run %s", r, handler)
	}
	finishRun(t, handler)
	dispatchMergeWake(t, issueID)
	if got := issueTaskIDs(t, issueID); len(got) != 2 {
		t.Fatalf("runs = %v, want the current run and the handler's only", got)
	}
}

// A receipt of another PR on the same issue is not reserved; its wake runs.
func TestPRMergeHandoffLeavesOtherPRReceiptsAlone(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241006
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	current := busyWithCurrentRun(t, issueID, agentID)
	triggerMergeWake(t, issueID, 999)
	finishRun(t, current)

	firePRWebhook(t, secret, installationID, 6, identifier+": work", "", "feat/che5241f", "merged")

	handler := issueTaskIDs(t, issueID)[1]
	if r := prMergeReceiptFor(t, issueID, 6); r.TaskID != handler {
		t.Fatalf("receipt of the merged PR = %+v, want reserved to run %s", r, handler)
	}
	if r := prMergeReceiptFor(t, issueID, 999); r.TaskID != "" || r.Processed {
		t.Fatalf("receipt of the other PR = %+v, want untouched", r)
	}
	finishRun(t, handler)
	dispatchMergeWake(t, issueID)
	if n := prMergeWakeRuns(t, issueID); n != 1 {
		t.Fatalf("wake runs = %d, want 1 for the other PR", n)
	}
	if r := prMergeReceiptFor(t, issueID, 999); !r.Processed {
		t.Fatalf("receipt of the other PR = %+v, want processed by its own wake", r)
	}
}

// A receipt reserved to another waiting run stays with that run.
func TestPRMergeHandoffLeavesReceiptOfAnotherRunAlone(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241007
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	firePRWebhook(t, secret, installationID, 7, identifier+": work", "", "feat/che5241g", "opened")
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET state='merged', merge_commit_sha='merge7' WHERE workspace_id=$1 AND pr_number=7`, testWorkspaceID); err != nil {
		t.Fatal(err)
	}
	current := busyWithCurrentRun(t, issueID, agentID)
	triggerMergeWake(t, issueID, 7)
	// Another run queued for the issue holds the receipt.
	var other string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority)
		SELECT agent_id, runtime_id, issue_id, 'queued', 0 FROM agent_task_queue WHERE id = $1 RETURNING id::text`, current).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE issue_wakeup_receipt SET task_id=$1 WHERE event_key='github:acme/widget#7' AND wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id=$2)`, other, issueID); err != nil {
		t.Fatal(err)
	}
	finishRun(t, current)

	prMergeAutoComplete(t, issueID)

	if r := prMergeReceiptFor(t, issueID, 7); r.TaskID != other || r.Processed {
		t.Fatalf("receipt after the handoff = %+v, want still reserved to run %s", r, other)
	}
}

// A handoff whose run is refused (the handler agent is paused) moves the
// status and reserves nothing.
func TestPRMergeHandoffRefusedRunReservesNothing(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5241008
	secret := "che5241-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, identifier, agentID := prHandoffIssue(t, installationID, true)
	setWorkspacePRMergeStatusForTest(t, "merged")
	firePRWebhook(t, secret, installationID, 8, identifier+": work", "", "feat/che5241h", "opened")
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET state='merged', merge_commit_sha='merge8' WHERE workspace_id=$1 AND pr_number=8`, testWorkspaceID); err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, agentID)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = NULL, scheduling_paused_by = NULL WHERE id = $1`, agentID)
	})

	prMergeAutoComplete(t, issueID)

	if status := issueStatusForTest(t, issueID); status != "merged" {
		t.Fatalf("status = %q, want merged: the move stays written", status)
	}
	if n := taskCountFor(t, issueID, agentID); n != 0 {
		t.Fatalf("runs = %d, want 0: the handoff run was refused", n)
	}
	for _, r := range prMergeReceipts(t, issueID) {
		if r.TaskID != "" {
			t.Fatalf("receipt %+v reserved by a refused handoff", r)
		}
	}
}

// CHE-12571: a closed-unmerged PR on an issue is a superseded attempt when
// another linked PR merged and none is still open. It must not block the
// merge decision, with or without include_child_prs.
func TestClassifyDeliveryPRsClosedSupersededDoesNotBlock(t *testing.T) {
	pr := func(n int32, state string) db.ListIssueLinkedPullRequestStatesRow {
		return db.ListIssueLinkedPullRequestStatesRow{PrNumber: n, State: state}
	}
	cases := []struct {
		name    string
		prs     []db.ListIssueLinkedPullRequestStatesRow
		include bool
		want    string
		wantPRs []int32
	}{
		{"closed then merged replacement", []db.ListIssueLinkedPullRequestStatesRow{pr(2609, "closed"), pr(2613, "merged")}, false, prAutoCompleteAllMerged, []int32{2613}},
		{"closed then merged replacement with children", []db.ListIssueLinkedPullRequestStatesRow{pr(2609, "closed"), pr(2613, "merged")}, true, prAutoCompleteAllMerged, []int32{2613}},
		{"only closed", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "closed"), pr(2, "closed")}, false, prAutoCompleteNotMerged, []int32{1, 2}},
		{"only closed with children", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "closed")}, true, prAutoCompleteNotMerged, []int32{1}},
		{"open beside merged waits", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "merged"), pr(2, "open"), pr(3, "closed")}, false, prAutoCompleteWaiting, []int32{2}},
		{"draft beside merged waits", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "merged"), pr(2, "draft")}, false, prAutoCompleteWaiting, []int32{2}},
		{"all merged", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "merged"), pr(2, "merged")}, false, prAutoCompleteAllMerged, []int32{1, 2}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, got := classifyDeliveryPRs(c.prs, c.include)
			if state != c.want {
				t.Fatalf("state = %q, want %q", state, c.want)
			}
			if len(got) != len(c.wantPRs) {
				t.Fatalf("PRs = %+v, want numbers %v", got, c.wantPRs)
			}
			for i, n := range c.wantPRs {
				if got[i].PrNumber != n {
					t.Fatalf("PRs = %+v, want numbers %v", got, c.wantPRs)
				}
			}
		})
	}
}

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

// The child path, through the real re-run. The parent's own PR is merged and
// its children hold it open; the last child closes (in SQL, so the closing
// write fires no re-run of its own); the parent's status write then fails.
// There is no owed row beforehand, so only the production failure path can
// leave one: remove owePRMergeRetry from maybeAutoCompleteIssue and this fails.
func TestPRMergeChildClosureFailureIsPersistedAndRetried(t *testing.T) {
	fixtureOwed(t)
	const installationID int64 = 12800004
	c := newPRChildCase(t, installationID, false, false)
	ctx := context.Background()
	ws, parent := parseUUID(testWorkspaceID), parseUUID(c.parentID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue_wakeup WHERE issue_id=$1 AND system_rule='pr_merge_owed'`, c.parentID)
	})
	firePRWebhook(t, c.secret, installationID, 41, c.parentIdentifier+": work", "", "feat/che12800-children", "merged")
	if got := prAutoCompleteStateForTest(t, c.parentID); got.BlockedReason != prAutoCompleteBlockedChildren {
		t.Fatalf("parent with open children = %+v, want blocked by open_children", got)
	}
	// The webhook's own attempt may have left a row; the case starts with none.
	if _, err := testPool.Exec(ctx, `DELETE FROM issue_wakeup WHERE issue_id=$1 AND system_rule='pr_merge_owed'`, c.parentID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `UPDATE issue SET status='done' WHERE id = ANY($1::uuid[])`, c.childIDs[:]); err != nil {
		t.Fatal(err)
	}

	// Fail the parent's status write, once, inside the re-run.
	original := testHandler.TxStarter
	t.Cleanup(func() { testHandler.TxStarter = original })
	refused := errors.New("parent status write refused")
	testHandler.TxStarter = hookedTxStarter{base: original, hook: func() error { return refused }}
	testHandler.rerunPRMergeForParents(ctx, parent)
	testHandler.TxStarter = original

	if got := c.parentStatus(t); got != "in_review" {
		t.Fatalf("parent = %q after a refused write, want in_review", got)
	}
	var pending bool
	if err := testPool.QueryRow(ctx,
		`SELECT next_fire_at > now() FROM issue_wakeup WHERE issue_id=$1 AND system_rule='pr_merge_owed'`, c.parentID).Scan(&pending); err != nil || !pending {
		t.Fatalf("want a pending owed retry, got pending=%v err=%v", pending, err)
	}
	if found, msg := owedLastError(t, c.parentID); !found || !strings.Contains(msg, "parent status write refused") {
		t.Fatalf("owed row found=%v last_error=%q, want the refusal recorded", found, msg)
	}
	got := prAutoCompleteStateForTest(t, c.parentID)
	if got.State != prAutoCompleteAllMerged || got.BlockedReason != prAutoCompleteBlockedFailed || !strings.Contains(got.BlockedMessage, "refused") {
		t.Fatalf("read model = %+v, want all_merged with transition_failed", got)
	}

	// The retry moves the parent once and clears both the row and the reason.
	if err := testHandler.runPRMergeOwed(ctx, ws, parent, func(ctx context.Context) error {
		return testHandler.autoCompleteIssue(ctx, ws, parent, nil)
	}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := c.parentStatus(t); got != "merged" {
		t.Fatalf("parent = %q after the retry, want merged", got)
	}
	if n := len(statusRows(t, c.parentID)); n != 1 {
		t.Fatalf("parent status_changed rows = %d, want exactly one move", n)
	}
	if found, _ := owedLastError(t, c.parentID); found {
		t.Fatal("the owed row must be deleted once the parent moved")
	}
	if got := prAutoCompleteStateForTest(t, c.parentID); got.BlockedReason != "" {
		t.Fatalf("one successful move must clear the reason, got %+v", got)
	}
}

// A merged PR whose target step (done) carries an outcome_measured block gate
// and has no handler: the gate refuses the move, the issue stays in_review, and
// the read model says why without promising a retry. The reason clears when the
// evidence lands. The gate stays enforced throughout.
func TestPRMergeOutcomeGateRefusalIsShownAndClears(t *testing.T) {
	fixtureOwed(t)
	const installationID int64 = 12800005
	secret := "che12800-outcome"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	seedTestCatalog(t)
	steps := []map[string]any{
		{"status_key": "backlog"}, {"status_key": "todo"}, {"status_key": "in_progress"},
		{"status_key": "in_review"}, {"status_key": "blocked"}, outcomeDoneStep,
	}
	wf := createTestWorkflowSteps(t, "PR outcome gate "+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "PR outcome gate project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	issue := prAutoCompleteTestIssue(t, "pr outcome gate", installationID)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx,
		`UPDATE issue SET project_id=$2, status='in_review', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, issue.ID, projectID); err != nil {
		t.Fatal(err)
	}
	setWorkspacePRMergeStatusForTest(t, "done")

	firePRWebhook(t, secret, installationID, 51, issue.Identifier+": work", "", "feat/che12800-outcome", "merged")

	if status, _, _ := issueStatusAndAssignee(t, issue.ID); status != "in_review" {
		t.Fatalf("status = %q, want in_review: the gate must hold without evidence", status)
	}
	got := prAutoCompleteStateForTest(t, issue.ID)
	if got.State != prAutoCompleteAllMerged || got.BlockedReason != prAutoCompleteBlockedOutcome || !strings.Contains(got.BlockedMessage, "outcome") {
		t.Fatalf("read model = %+v, want all_merged blocked by outcome_evidence_missing", got)
	}
	if strings.Contains(got.BlockedMessage, "retried") {
		t.Fatalf("the message must not promise a retry: %q", got.BlockedMessage)
	}
	if found, _ := owedLastError(t, issue.ID); found {
		t.Fatal("an outcome refusal owes no retry: the owed row must not stay")
	}

	req := withURLParam(newRequest(http.MethodPost, "/api/issues/"+issue.ID+"/comments", map[string]any{"content": outcomeEvidence}), "id", issue.ID)
	testutil.Call(t, testHandler.CreateComment, req).Want(http.StatusCreated)
	if got := prAutoCompleteStateForTest(t, issue.ID); got.BlockedReason == prAutoCompleteBlockedOutcome {
		t.Fatalf("the reason must clear once the evidence is recorded, got %+v", got)
	}
}

// CHE-5245: while pr_merge_status is not none, a stored pr.merged edge does not
// move an issue by itself: it calls the PR merge decision (the bridge), which
// is the one writer. With none, the edge moves the issue as before.

var bridgeSteps = []map[string]any{
	{"status_key": "backlog"},
	{"status_key": "todo"},
	{"status_key": "in_progress"},
	{"status_key": "in_review", "edges": []map[string]any{
		{"to": "merged", "guard": "pr.merged", "timeout": "336h", "on_timeout": "blocked"},
		{"to": "in_progress", "guard": "pr.checks_red", "timeout": "336h", "on_timeout": "blocked"},
	}},
	{"status_key": "merged"},
	{"status_key": "blocked"},
}

// bridgeIssue is an issue in_review on bridgeSteps whose own PR is open. The
// merge is set later by mergeOwnPR, so no GitHub event reaches the decision.
func bridgeIssue(t *testing.T, installationID int64, prNumber int32, secret string) (issueID, agentID string) {
	t.Helper()
	giveBackRunBudgetHooks()
	seedTestCatalog(t)
	// A new pr.merged edge is refused while a status is chosen; the test picks
	// one after the workflow exists.
	setWorkspacePRMergeStatusForTest(t, "none")
	if dbfx.Count(t, `SELECT count(*) FROM issue_status WHERE workspace_id=$1 AND key='merged'`, testWorkspaceID) == 0 {
		createTestCustomStatus(t, "merged", "started")
	}
	agentID = seededReadyAgentID(t)
	wf := createTestWorkflowSteps(t, "Bridge "+workflowTestSuffix(), bridgeSteps)
	setWorkflowHandoff(t, wf.ID, "merged", handToAgent(agentID, "Verify landing.")).Want(http.StatusOK)
	projectID := createWorkflowTestProject(t, "Bridge project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	issue := prAutoCompleteTestIssue(t, "bridge", installationID)
	firePRWebhook(t, secret, installationID, prNumber, issue.Identifier+": work", "", "feat/bridge", "opened")
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET project_id=$2, status='in_review', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, issue.ID, projectID); err != nil {
		t.Fatal(err)
	}
	return issue.ID, agentID
}

// mergeOwnPR marks the issue's PRs merged without a webhook, as a PR that
// merged before the issue entered the step.
func mergeOwnPR(t *testing.T, issueID string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`UPDATE github_pull_request SET state='merged', merged_at=now(), merge_commit_sha='bridge-merge'
		 WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id=$1)`, issueID); err != nil {
		t.Fatal(err)
	}
}

func wakeEdgeNow(t *testing.T, issueID string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue_wakeup SET next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, issueID); err != nil {
		t.Fatal(err)
	}
}

func lastStatusSource(t *testing.T, issueID string) any {
	t.Helper()
	rows := statusRows(t, issueID)
	if len(rows) == 0 {
		t.Fatal("no status_changed row")
	}
	return rows[len(rows)-1]["source"]
}

func TestPRMergeBridgeMovesThroughDecisionWithOneRun(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5245001
	secret := "che5245-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, agentID := bridgeIssue(t, installationID, 1, secret)
	setWorkspacePRMergeStatusForTest(t, "merged")
	mergeOwnPR(t, issueID)

	tickEdges(t)

	wantHandedOff(t, issueID, agentID)
	if got := lastStatusSource(t, issueID); got != "pr_automation" {
		t.Fatalf("status change source = %v, want pr_automation (the decision, not the edge)", got)
	}
	tickEdges(t)
	if n := taskCountFor(t, issueID, agentID); n != 1 {
		t.Fatalf("handler runs after a second pass = %d, want 1", n)
	}
}

// A decision that fails writes nothing; the watch looks again and the next pass
// moves the issue once.
func TestPRMergeBridgeErrorReschedulesThenMovesOnce(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5245002
	secret := "che5245-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, agentID := bridgeIssue(t, installationID, 2, secret)
	setWorkspacePRMergeStatusForTest(t, "merged")
	mergeOwnPR(t, issueID)
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE OR REPLACE FUNCTION che5245_refuse() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'che5245 refuse'; END $$ LANGUAGE plpgsql`,
		`CREATE TRIGGER che5245_refuse BEFORE UPDATE ON issue FOR EACH ROW WHEN (NEW.status = 'merged') EXECUTE FUNCTION che5245_refuse()`,
	} {
		if _, err := testPool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		testPool.Exec(ctx, `DROP TRIGGER IF EXISTS che5245_refuse ON issue`)
		testPool.Exec(ctx, `DROP FUNCTION IF EXISTS che5245_refuse()`)
	}
	t.Cleanup(drop)

	// The scheduler reports the failed pass and keeps the watch.
	err := (&service.IssueWakeupService{Tasks: testHandler.TaskService}).TickWorkspaces(ctx, parseUUID(testWorkspaceID))
	if err == nil || !strings.Contains(err.Error(), "che5245 refuse") {
		t.Fatalf("tick error = %v, want the refused write", err)
	}

	if got := issueStatusForTest(t, issueID); got != "in_review" {
		t.Fatalf("a failed decision left the issue at %q, want in_review", got)
	}
	var due time.Time
	if err := testPool.QueryRow(ctx, `SELECT next_fire_at FROM issue_wakeup WHERE issue_id=$1 AND system_rule='workflow_edges'`, issueID).Scan(&due); err != nil {
		t.Fatalf("the watch is gone after a failed decision: %v", err)
	}
	if !due.After(time.Now()) {
		t.Fatalf("the watch is due at %s after a failed decision, want a later pass", due)
	}
	drop()
	wakeEdgeNow(t, issueID)
	tickEdges(t)
	wantHandedOff(t, issueID, agentID)
	if got := lastStatusSource(t, issueID); got != "pr_automation" {
		t.Fatalf("status change source = %v, want pr_automation", got)
	}
	if rows := statusRows(t, issueID); len(rows) != 1 {
		t.Fatalf("status_changed rows = %d, want 1", len(rows))
	}
}

// Rollback: the settings PATCH back to none hands the edge its moves again.
func TestPRMergeBridgeRollbackRestoresEdgeMoves(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5245003
	secret := "che5245-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	first, agentID := bridgeIssue(t, installationID, 3, secret)
	setWorkspacePRMergeStatusForTest(t, "merged")
	mergeOwnPR(t, first)
	tickEdges(t)
	wantHandedOff(t, first, agentID)

	second, agentID := bridgeIssue(t, installationID, 4, secret)
	patch := withURLParam(newRequest("PATCH", "/api/workspaces/"+testWorkspaceID, map[string]any{"settings": map[string]any{"pr_merge_status": "none"}}), "id", testWorkspaceID)
	testutil.Call(t, testHandler.UpdateWorkspace, patch).Want(http.StatusOK)
	mergeOwnPR(t, second)

	tickEdges(t)

	wantHandedOff(t, second, agentID)
	if got := lastStatusSource(t, second); got == "pr_automation" {
		t.Fatalf("status change source = %v, want the edge to move the issue after the rollback", got)
	}
}

// With a status chosen, the merge event moves the issue directly: the step's
// pr.merged edge no longer makes the decision stand down (workflow_owned).
func TestPRMergeEventMovesIssueDespitePRMergedEdge(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5245004
	secret := "che5245-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issueID, agentID := bridgeIssue(t, installationID, 5, secret)
	setWorkspacePRMergeStatusForTest(t, "merged")

	firePRWebhook(t, secret, installationID, 5, "bridge", "", "feat/bridge", "merged")

	wantHandedOff(t, issueID, agentID)
	if got := prAutoCompleteStateForTest(t, issueID).State; got == "workflow_owned" {
		t.Fatalf("auto_complete state = %q, want it removed", got)
	}
}

// Other edges and the deadline keep working while the bridge is on.
func TestPRMergeBridgeKeepsChecksRedAndDeadline(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	const installationID int64 = 5245005
	secret := "che5245-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	ctx := context.Background()

	t.Run("checks red", func(t *testing.T) {
		issueID, _ := bridgeIssue(t, installationID, 6, secret)
		setWorkspacePRMergeStatusForTest(t, "merged")
		const prNum int32 = 6
		if _, err := testPool.Exec(ctx, `UPDATE github_pull_request SET checks_rollup_state='FAILURE', head_sha='bridge-head', snapshot_head_sha='bridge-head' WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum); err != nil {
			t.Fatal(err)
		}
		if _, err := testPool.Exec(ctx, `INSERT INTO github_pull_request_check_run (pr_id, head_sha, ordinal, name, status, conclusion, red_cause)
			SELECT id, head_sha, 0, 'backend-tests', 'completed', 'failure', 'pr' FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum); err != nil {
			t.Fatal(err)
		}
		wakeEdgeNow(t, issueID)
		tickEdges(t)
		if got := issueStatusForTest(t, issueID); got != "in_progress" {
			t.Fatalf("a PR-caused red left the issue at %q, want in_progress", got)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		issueID, _ := bridgeIssue(t, installationID+1, 7, secret)
		setWorkspacePRMergeStatusForTest(t, "merged")
		if _, err := testPool.Exec(ctx, `UPDATE issue_wakeup SET created_at=now()-interval '400 hours', next_fire_at=now() WHERE issue_id=$1 AND system_rule='workflow_edges'`, issueID); err != nil {
			t.Fatal(err)
		}
		tickEdges(t)
		if got := issueStatusForTest(t, issueID); got != "blocked" {
			t.Fatalf("an open PR past 336h left the issue at %q, want blocked", got)
		}
	})
}

func saveBridgeWorkflow(t *testing.T, id string, steps []map[string]any) *testutil.Response {
	t.Helper()
	req := withURLParam(workflowRequest("PUT", "/api/issue-workflows/"+id, map[string]any{"steps": steps, "lint_override": "bare-status fixture"}), "id", id)
	req.Header.Set("X-Actor-Source", "interactive_jwt")
	return testutil.Call(t, testHandler.UpdateIssueWorkflow, req)
}

var bridgeStepsNoEdge = []map[string]any{
	{"status_key": "backlog"}, {"status_key": "todo"}, {"status_key": "in_progress"},
	{"status_key": "in_review"}, {"status_key": "merged"}, {"status_key": "blocked"},
}

func TestPRMergedEdgeSaveFollowsSetting(t *testing.T) {
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	seedTestCatalog(t)
	createTestCustomStatus(t, "merged", "started")

	t.Run("refused while a status is chosen", func(t *testing.T) {
		setWorkspacePRMergeStatusForTest(t, "merged")
		wf := createTestWorkflowSteps(t, "Refuse "+workflowTestSuffix(), bridgeStepsNoEdge)
		res := saveBridgeWorkflow(t, wf.ID, bridgeSteps).Want(http.StatusBadRequest)
		if body := res.Body.String(); !strings.Contains(body, "Settings → Code") || !strings.Contains(body, "pr.merged") {
			t.Fatalf("refusal = %s, want it to name pr.merged and Settings → Code", body)
		}
	})

	t.Run("accepted with none", func(t *testing.T) {
		setWorkspacePRMergeStatusForTest(t, "none")
		wf := createTestWorkflowSteps(t, "Accept "+workflowTestSuffix(), bridgeStepsNoEdge)
		saveBridgeWorkflow(t, wf.ID, bridgeSteps).Want(http.StatusOK)
	})

	t.Run("a stored edge loads and saves in both cases", func(t *testing.T) {
		setWorkspacePRMergeStatusForTest(t, "none")
		wf := createTestWorkflowSteps(t, "Stored "+workflowTestSuffix(), bridgeSteps)
		setWorkspacePRMergeStatusForTest(t, "merged")
		saveBridgeWorkflow(t, wf.ID, bridgeSteps).Want(http.StatusOK)
		req := withURLParam(workflowRequest("PUT", "/api/issue-workflows/"+wf.ID, map[string]any{"name": "Renamed " + workflowTestSuffix(), "lint_override": "bare-status fixture"}), "id", wf.ID)
		req.Header.Set("X-Actor-Source", "interactive_jwt")
		testutil.Call(t, testHandler.UpdateIssueWorkflow, req).Want(http.StatusOK)
	})
}
