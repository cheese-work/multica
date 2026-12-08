package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Per-issue workflow override (CHE-1986).

func setIssueOverride(t *testing.T, issueID, workflowID string) {
	t.Helper()
	dbfx.Exec(t, `UPDATE issue SET workflow_id = $2 WHERE id = $1`, issueID, workflowID)
}

func issueOverride(t *testing.T, issueID string) string {
	t.Helper()
	var id *string
	dbfx.QueryRow(t, `SELECT workflow_id::text FROM issue WHERE id = $1`, issueID).Scan(&id)
	if id == nil {
		return ""
	}
	return *id
}

// putIssueWorkflow sets (id != "") or clears (id == "") an issue's override.
func putIssueWorkflow(t *testing.T, issueID, workflowID string) *testutil.Response {
	t.Helper()
	body := map[string]any{"workflow_id": nil}
	if workflowID != "" {
		body["workflow_id"] = workflowID
	}
	req := withURLParam(withActorSource(newRequest("PUT", "/api/issues/"+issueID+"/workflow", body), "interactive_jwt"), "id", issueID)
	return testutil.Call(t, testHandler.SetIssueWorkflow, req)
}

// taskInState queues a task for the issue in the given state; live states
// need the agent's runtime.
func taskInState(t *testing.T, agentID, issueID, state string) {
	t.Helper()
	dbfx.Task(t, agentID, testutil.Cols{
		"issue_id": issueID, "status": state,
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agentID + "')"),
	})
}

func workflowHandoffPreview(t *testing.T, issueID, status string) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest("GET", "/api/issues/"+issueID+"/workflow-handoff?status="+status, nil), "id", issueID)
	return testutil.Call(t, testHandler.PreviewWorkflowHandoff, req)
}

// Two issues of one project can follow different workflows: the preview and
// the batch write judge each against its own.
func TestMixedOverridesInOneProjectPreviewAndBatch(t *testing.T) {
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	limited := createTestWorkflow(t, "Limited "+workflowTestSuffix())
	wide := createTestWorkflow(t, "Wide "+workflowTestSuffix(), "in_progress")
	projectID := createWorkflowTestProject(t, "Override mixed project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": limited.ID}).Want(http.StatusOK)
	inherits := dbfx.Issue(t, "inherits", testutil.Cols{"project_id": projectID, "status": "todo"})
	overridden := dbfx.Issue(t, "overridden", testutil.Cols{"project_id": projectID, "status": "todo"})
	setIssueOverride(t, overridden, wide.ID)

	workflowHandoffPreview(t, inherits, "in_progress").Want(http.StatusBadRequest)
	workflowHandoffPreview(t, overridden, "in_progress").Want(http.StatusOK)

	testutil.Call(t, testHandler.BatchUpdateIssues, newRequest("POST", "/api/issues/batch?workspace_id="+testWorkspaceID, map[string]any{
		"issue_ids": []string{inherits, overridden},
		"updates":   map[string]any{"status": "in_progress"},
	})).Want(http.StatusOK)
	wantIssueStatus(t, overridden, "in_progress")
	wantIssueStatus(t, inherits, "todo")
}

// A project workflow change moves only the issues that follow the project.
func TestProjectWorkflowRemapSkipsOverriddenIssues(t *testing.T) {
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	from := createTestWorkflow(t, "Remap from "+workflowTestSuffix(), "in_progress")
	to := createTestWorkflow(t, "Remap to "+workflowTestSuffix())
	projectID := createWorkflowTestProject(t, "Override remap project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": from.ID}).Want(http.StatusOK)
	inherits := dbfx.Issue(t, "remap inherits", testutil.Cols{"project_id": projectID, "status": "in_progress"})
	overridden := dbfx.Issue(t, "remap overridden", testutil.Cols{"project_id": projectID, "status": "in_progress"})
	setIssueOverride(t, overridden, from.ID)

	setProjectWorkflow(t, projectID, map[string]any{
		"workflow_id": to.ID, "status_mapping": map[string]string{"in_progress": "todo"},
	}).Want(http.StatusOK)

	wantIssueStatus(t, inherits, "todo")
	wantIssueStatus(t, overridden, "in_progress")
}

func TestDeleteWorkflowRefusedWhileAnIssueOverridesToIt(t *testing.T) {
	seedTestCatalog(t)
	wf := createTestWorkflow(t, "Referenced "+workflowTestSuffix())
	issueID := dbfx.Issue(t, "references", testutil.Cols{"status": "todo"})
	setIssueOverride(t, issueID, wf.ID)

	del := func() *testutil.Response {
		return testutil.Call(t, testHandler.DeleteIssueWorkflow, withURLParam(workflowRequest("DELETE", "/api/issue-workflows/"+wf.ID, nil), "id", wf.ID))
	}
	if code := del().Want(http.StatusConflict).Map()["code"]; code != "workflow_in_use" {
		t.Fatalf("code = %v, want workflow_in_use", code)
	}
	if issueOverride(t, issueID) != wf.ID {
		t.Fatal("the refused delete changed the override")
	}
	dbfx.Exec(t, `UPDATE issue SET workflow_id = NULL WHERE id = $1`, issueID)
	del().Want(http.StatusNoContent)
}

func TestIssueOutsideAProjectHasNoWorkflowWithoutAnOverride(t *testing.T) {
	seedTestCatalog(t)
	issueID := dbfx.Issue(t, "no project", testutil.Cols{"status": "todo"})
	issue, err := testHandler.Queries.GetIssue(context.Background(), util.MustParseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if got := testHandler.claimProjectWorkflow(context.Background(), issue, nil, false, false); got != nil {
		t.Fatalf("an issue with no project and no override got a workflow brief:\n%s", got.Brief)
	}
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
}

// A stored Default (MUL-8250) limits issues outside a project, but an
// override on such an issue is the workflow that judges it. Taking the
// upstream resolution unchanged would judge it by the Default and let the
// move through. (CHE-3459)
func TestOverrideBeatsStoredDefaultOutsideAProject(t *testing.T) {
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	testutil.Call(t, testHandler.ListIssueWorkflows, workflowRequest("GET", "/api/issue-workflows", nil)).Want(http.StatusOK)
	wf := createTestWorkflow(t, "Beats Default "+workflowTestSuffix(), "in_review")
	issueID := dbfx.Issue(t, "override beats default", testutil.Cols{"status": "todo"})
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	updateIssueForTest(t, issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)
	setIssueOverride(t, issueID, wf.ID)

	if code := updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusBadRequest).Map()["code"]; code != "status_not_in_workflow" {
		t.Fatalf("code = %v, want status_not_in_workflow: the override, not the stored Default, judges the move", code)
	}
	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
}

// On create, outside a project, an override lists the statuses the new issue
// may take, not the stored Default: a status only the override lists is
// accepted, and one only the Default lists is refused. (CHE-3459)
func TestCreateOutsideAProjectJudgesByTheOverrideNotTheStoredDefault(t *testing.T) {
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	key := "only_override"
	createTestCustomStatus(t, key, "started")
	wf := createTestWorkflow(t, "Create beats Default "+workflowTestSuffix(), key)
	// Store the Default, then take key out of it: only the override lists key.
	testutil.Call(t, testHandler.ListIssueWorkflows, workflowRequest("GET", "/api/issue-workflows", nil)).Want(http.StatusOK)
	if err := testHandler.Queries.RemoveStatusFromDefaultIssueWorkflow(context.Background(), db.RemoveStatusFromDefaultIssueWorkflowParams{
		WorkspaceID: util.MustParseUUID(testWorkspaceID), StatusKey: key,
	}); err != nil {
		t.Fatal(err)
	}
	create := func(body map[string]any) *testutil.Response {
		return testutil.Call(t, testHandler.CreateIssue, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, body))
	}

	var created struct {
		ID string `json:"id"`
	}
	create(map[string]any{"title": "listed only by the override " + workflowTestSuffix(), "status": key, "workflow_id": wf.ID}).
		Want(http.StatusCreated).JSON(&created)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, created.ID) })
	if got := issueOverride(t, created.ID); got != wf.ID {
		t.Fatalf("stored override = %q, want %q", got, wf.ID)
	}
	// No override: the stored Default still judges, and it does not list key.
	create(map[string]any{"title": "no override " + workflowTestSuffix(), "status": key}).
		Want(http.StatusBadRequest)
}

// Creating with an override that omits the requested status is an error, not
// the silent restart on todo a Default or project workflow gets. (CHE-3459)
func TestServiceCreateWithOverrideRefusesAnUnlistedStatus(t *testing.T) {
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	testutil.Call(t, testHandler.ListIssueWorkflows, workflowRequest("GET", "/api/issue-workflows", nil)).Want(http.StatusOK)
	wf := createTestWorkflow(t, "Create unlisted "+workflowTestSuffix())
	_, err := testHandler.IssueService.Create(context.Background(), service.IssueCreateParams{
		WorkspaceID: util.MustParseUUID(testWorkspaceID), Title: "override omits status " + workflowTestSuffix(),
		Status: "in_progress", Priority: "none", CreatorType: "member", CreatorID: util.MustParseUUID(testUserID),
		WorkflowID: util.MustParseUUID(wf.ID),
	}, service.IssueCreateOpts{})
	if err == nil {
		t.Fatal("create with an override that omits in_progress succeeded; want a status_not_in_workflow error")
	}
}

// Outside a project an override still applies its status list, but a handler
// relative to the project (the lead) has nobody to resolve to.
func TestOverrideOutsideAProjectResolvesNoRelativeHandler(t *testing.T) {
	seedTestCatalog(t)
	wf := createTestWorkflow(t, "Lead handoff "+workflowTestSuffix(), "in_review")
	setWorkflowHandoff(t, wf.ID, "in_review", map[string]any{"handler": map[string]any{"type": "project_lead"}}).Want(http.StatusOK)
	issueID := dbfx.Issue(t, "override no project", testutil.Cols{"status": "todo"})
	setIssueOverride(t, issueID, wf.ID)

	body := updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusBadRequest).Map()
	if body["code"] != "status_not_in_workflow" {
		t.Fatalf("code = %v, want status_not_in_workflow: the override lists no in_progress", body["code"])
	}
	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
	if _, at, _ := issueStatusAndAssignee(t, issueID); at != "" {
		t.Fatalf("assignee type = %q, want none: the project lead resolves to nobody", at)
	}
	tasks, err := testHandler.Queries.ListTasksByIssue(context.Background(), util.MustParseUUID(issueID))
	if err != nil || len(tasks) != 0 {
		t.Fatalf("tasks = %d (%v), want no handoff run", len(tasks), err)
	}
}

// An effective-workflow switch is refused while the issue has a task in any
// of the five live states: a deferred retry keeps its old workflow step.
func TestSwitchRefusedWhileTheIssueHasALiveTask(t *testing.T) {
	seedTestCatalog(t)
	agentID := seededReadyAgentID(t)
	wf := createTestWorkflow(t, "Switch live "+workflowTestSuffix(), "in_progress")
	for _, state := range []string{"queued", "dispatched", "waiting_local_directory", "running", "deferred"} {
		t.Run(state, func(t *testing.T) {
			issueID := dbfx.Issue(t, "live "+state, testutil.Cols{"status": "todo"})
			taskInState(t, agentID, issueID, state)

			putIssueWorkflow(t, issueID, wf.ID).Want(http.StatusConflict)

			if got := issueOverride(t, issueID); got != "" {
				t.Fatalf("override = %q after a refused switch, want none", got)
			}
			wantIssueStatus(t, issueID, "todo")
		})
	}
}

func TestSwitchAllowedWithOnlyTerminalOrNoTasks(t *testing.T) {
	seedTestCatalog(t)
	agentID := seededReadyAgentID(t)
	wf := createTestWorkflow(t, "Switch idle "+workflowTestSuffix(), "in_progress")
	for _, state := range []string{"completed", "failed", "cancelled", ""} {
		name := state
		if name == "" {
			name = "no tasks"
		}
		t.Run(name, func(t *testing.T) {
			issueID := dbfx.Issue(t, "idle "+name, testutil.Cols{"status": "todo"})
			if state != "" {
				taskInState(t, agentID, issueID, state)
			}
			putIssueWorkflow(t, issueID, wf.ID).Want(http.StatusOK)
			if got := issueOverride(t, issueID); got != wf.ID {
				t.Fatalf("override = %q, want %q", got, wf.ID)
			}
			// An explicit null returns the issue to inheritance.
			putIssueWorkflow(t, issueID, "").Want(http.StatusOK)
			if got := issueOverride(t, issueID); got != "" {
				t.Fatalf("override = %q after reset, want none", got)
			}
		})
	}
}

func TestSwitchRefusedWhenTheWorkflowLacksTheCurrentStatus(t *testing.T) {
	seedTestCatalog(t)
	limited := createTestWorkflow(t, "Switch lacking "+workflowTestSuffix())
	issueID := dbfx.Issue(t, "needs in_progress", testutil.Cols{"status": "in_progress"})

	putIssueWorkflow(t, issueID, limited.ID).Want(http.StatusBadRequest)

	if got := issueOverride(t, issueID); got != "" {
		t.Fatalf("override = %q after a refused switch, want none", got)
	}
	wantIssueStatus(t, issueID, "in_progress")
}

func TestSwitchChangesNoAssigneeAndStartsNoRun(t *testing.T) {
	seedTestCatalog(t)
	agentID := seededReadyAgentID(t)
	wf := createTestWorkflow(t, "Switch admin "+workflowTestSuffix(), "in_progress")
	setWorkflowHandoff(t, wf.ID, "in_progress", handToAgent(agentID, "do it")).Want(http.StatusOK)
	issueID := dbfx.Issue(t, "admin switch", testutil.Cols{"status": "in_progress"})

	putIssueWorkflow(t, issueID, wf.ID).Want(http.StatusOK)

	if _, at, _ := issueStatusAndAssignee(t, issueID); at != "" {
		t.Fatalf("assignee type = %q, want none: a switch is administrative", at)
	}
	tasks, err := testHandler.Queries.ListTasksByIssue(context.Background(), util.MustParseUUID(issueID))
	if err != nil || len(tasks) != 0 {
		t.Fatalf("tasks = %d (%v), want none", len(tasks), err)
	}
}

func TestSwitchValidatesWorkflowAndCaller(t *testing.T) {
	seedTestCatalog(t)
	withFeatureFlag(t, testHandler, featureflags.ProjectWorkflowsV1, true)
	issueID := dbfx.Issue(t, "validate", testutil.Cols{"status": "todo"})
	putIssueWorkflow(t, issueID, "00000000-0000-0000-0000-000000000001").Want(http.StatusBadRequest)

	suffix := workflowTestSuffix()
	userID := dbfx.User(t, "Override member "+suffix, "override-member-"+suffix+"@example.com")
	dbfx.Member(t, testWorkspaceID, userID, "member")
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM member WHERE user_id = $1`, userID)
		testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, userID)
	})
	wf := createTestWorkflow(t, "Switch caller "+suffix)
	req := withURLParam(newRequest("PUT", "/api/issues/"+issueID+"/workflow", map[string]any{"workflow_id": wf.ID}), "id", issueID)
	req.Header.Set("X-User-ID", userID)
	testutil.Call(t, testHandler.SetIssueWorkflow, req).Want(http.StatusForbidden)
}

func TestCreateIssueWithAWorkflowOverride(t *testing.T) {
	seedTestCatalog(t)
	wf := createTestWorkflow(t, "Create override "+workflowTestSuffix(), "in_progress")
	create := func(body map[string]any) *testutil.Response {
		return testutil.Call(t, testHandler.CreateIssue, newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, body))
	}

	var created struct {
		ID         string  `json:"id"`
		WorkflowID *string `json:"workflow_id"`
	}
	create(map[string]any{"title": "override create " + workflowTestSuffix(), "status": "in_progress", "workflow_id": wf.ID}).
		Want(http.StatusCreated).JSON(&created)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, created.ID) })
	if created.WorkflowID == nil || *created.WorkflowID != wf.ID {
		t.Fatalf("response workflow_id = %v, want %s", created.WorkflowID, wf.ID)
	}
	if got := issueOverride(t, created.ID); got != wf.ID {
		t.Fatalf("stored override = %q, want %q", got, wf.ID)
	}

	// done is a fixed step, so it is listed; an unlisted status is rejected.
	limited := createTestWorkflow(t, "Create limited "+workflowTestSuffix())
	create(map[string]any{"title": "override reject " + workflowTestSuffix(), "status": "in_progress", "workflow_id": limited.ID}).
		Want(http.StatusBadRequest)
	create(map[string]any{"title": "override missing " + workflowTestSuffix(), "workflow_id": "00000000-0000-0000-0000-000000000001"}).
		Want(http.StatusBadRequest)
}

// Issues that override to a workflow are not remapped, so an edit cannot drop
// a status one of them holds.
func TestEditWorkflowKeepsStatusesHeldByOverriddenIssues(t *testing.T) {
	seedTestCatalog(t)
	wf := createTestWorkflow(t, "Edit held "+workflowTestSuffix(), "in_progress")
	issueID := dbfx.Issue(t, "holds in_progress", testutil.Cols{"status": "in_progress"})
	setIssueOverride(t, issueID, wf.ID)

	patch := withURLParam(workflowEditRequest("PATCH", "/api/issue-workflows/"+wf.ID, map[string]any{"steps": statusSteps("backlog", "blocked")}), "id", wf.ID)
	if code := testutil.Call(t, testHandler.UpdateIssueWorkflow, patch).Want(http.StatusConflict).Map()["code"]; code != "workflow_in_use" {
		t.Fatalf("code = %v, want workflow_in_use", code)
	}
}

// Only an explicit null resets the override: a body without the field is a
// malformed request and leaves the issue as it was.
func TestSwitchRequiresTheWorkflowIDField(t *testing.T) {
	seedTestCatalog(t)
	withFeatureFlag(t, testHandler, featureflags.ProjectWorkflowsV1, true)
	wf := createTestWorkflow(t, "Switch field "+workflowTestSuffix())
	issueID := dbfx.Issue(t, "keeps override", testutil.Cols{"status": "todo"})
	setIssueOverride(t, issueID, wf.ID)

	for name, body := range map[string]map[string]any{"empty body": {}, "other fields only": {"title": "x"}} {
		t.Run(name, func(t *testing.T) {
			req := withURLParam(newRequest("PUT", "/api/issues/"+issueID+"/workflow", body), "id", issueID)
			testutil.Call(t, testHandler.SetIssueWorkflow, req).Want(http.StatusBadRequest)
			if got := issueOverride(t, issueID); got != wf.ID {
				t.Fatalf("override = %q after a body without workflow_id, want it kept", got)
			}
		})
	}
	// An empty string is a value, not a reset.
	req := withURLParam(newRequest("PUT", "/api/issues/"+issueID+"/workflow", map[string]any{"workflow_id": ""}), "id", issueID)
	testutil.Call(t, testHandler.SetIssueWorkflow, req).Want(http.StatusBadRequest)
	if got := issueOverride(t, issueID); got != wf.ID {
		t.Fatalf("override = %q after an empty workflow_id, want it kept", got)
	}
	putIssueWorkflow(t, issueID, "").Want(http.StatusOK)
	if got := issueOverride(t, issueID); got != "" {
		t.Fatalf("override = %q after explicit null, want none", got)
	}
}

// A switch bumps the issue revision, so it honours the caller's expected
// revision like any other issue write.
func TestSwitchHonoursExpectedRevision(t *testing.T) {
	seedTestCatalog(t)
	wf := createTestWorkflow(t, "Switch revision "+workflowTestSuffix())
	issueID := dbfx.Issue(t, "revision", testutil.Cols{"status": "todo"})
	var revision int64
	dbfx.QueryRow(t, `SELECT revision FROM issue WHERE id = $1`, issueID).Scan(&revision)
	put := func(expected int64) *testutil.Response {
		req := withURLParam(newRequest("PUT", "/api/issues/"+issueID+"/workflow",
			map[string]any{"workflow_id": wf.ID, "expected_revision": expected}), "id", issueID)
		return testutil.Call(t, testHandler.SetIssueWorkflow, req)
	}

	if code := put(revision + 7).Want(http.StatusConflict).Map()["code"]; code != "revision_conflict" {
		t.Fatalf("code = %v, want revision_conflict", code)
	}
	if got := issueOverride(t, issueID); got != "" {
		t.Fatalf("override = %q after a stale revision, want none", got)
	}
	var got struct {
		Revision int64 `json:"revision"`
	}
	put(revision).Want(http.StatusOK).JSON(&got)
	if got.Revision != revision+1 {
		t.Fatalf("response revision = %d, want %d: the caller chains the next write on it", got.Revision, revision+1)
	}
}

// A green CI head advances an issue by the workflow the issue follows, so an
// override with the flag moves an issue whose project's workflow has none.
func TestCIGreenAdvancesByTheIssuesOverrideWorkflow(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	const installationID int64 = 1986001
	const prNumber int32 = 198601
	fx := newPRMergeWebhookFixture(t, installationID)
	wf := createTestWorkflowSteps(t, "CI override "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "advance_on_ci_green": true},
		{"status_key": "in_review"},
		{"status_key": "blocked"},
	})
	projectID := createWorkflowTestProject(t, "CI override project")
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET project_id=$2, workflow_id=$3, status='in_progress', assignee_type=NULL, assignee_id=NULL WHERE id=$1`, fx.child.ID, projectID, wf.ID); err != nil {
		t.Fatal(err)
	}
	linkedPRForWakeup(t, fx, installationID, prNumber, "green-ovr-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	snap := newGreenSnapshot("green-ovr-a")
	refresh := startSnapshotRefresh(t, installationID, prNumber, snap.get)

	snap.set(t, prNumber, "green-ovr-a", "SUCCESS")
	refresh()
	wantIssueStatus(t, fx.child.ID, "in_review")
}

// A sub-issue created from a captured comment honours the workflow override the
// dialog sends, through the same validation as an ordinary create.
func TestCommentSubIssueWithAWorkflowOverride(t *testing.T) {
	seedTestCatalog(t)
	syncIssueCounter(t)
	wf := createTestWorkflow(t, "Comment override "+workflowTestSuffix(), "in_progress")
	limited := createTestWorkflow(t, "Comment limited "+workflowTestSuffix())
	sourceID := dbfx.Issue(t, "comment override source", testutil.Cols{"status": "todo"})
	anchorID := dbfx.Comment(t, sourceID, "anchor comment")
	syncIssueCounter(t)
	build, err := service.BuildSourceContext(context.Background(), testHandler.Queries, util.MustParseUUID(testWorkspaceID), util.MustParseUUID(anchorID))
	if err != nil {
		t.Fatal(err)
	}
	create := func(issue map[string]any) *testutil.Response {
		req := withURLParam(newRequest("POST", "/api/comments/"+anchorID+"/sub-issues?workspace_id="+testWorkspaceID, map[string]any{
			"mode": "manual", "capture_token": build.Token, "issue": issue,
		}), "commentId", anchorID)
		return testutil.Call(t, testHandler.CreateCommentSubIssue, req)
	}

	var created struct {
		ID         string  `json:"id"`
		WorkflowID *string `json:"workflow_id"`
	}
	create(map[string]any{"title": "comment override " + workflowTestSuffix(), "status": "in_progress", "workflow_id": wf.ID}).
		Want(http.StatusCreated).JSON(&created)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue_source_context WHERE issue_id = $1`, util.MustParseUUID(created.ID))
		testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, util.MustParseUUID(created.ID))
	})
	if created.WorkflowID == nil || *created.WorkflowID != wf.ID {
		t.Fatalf("response workflow_id = %v, want %s", created.WorkflowID, wf.ID)
	}
	if got := issueOverride(t, created.ID); got != wf.ID {
		t.Fatalf("stored override = %q, want %q", got, wf.ID)
	}

	// The same rejections as an ordinary create.
	create(map[string]any{"title": "comment reject " + workflowTestSuffix(), "status": "in_progress", "workflow_id": limited.ID}).
		Want(http.StatusBadRequest)
	create(map[string]any{"title": "comment missing " + workflowTestSuffix(), "workflow_id": "00000000-0000-0000-0000-000000000001"}).
		Want(http.StatusBadRequest)
	create(map[string]any{"title": "comment bad " + workflowTestSuffix(), "workflow_id": "not-a-uuid"}).
		Want(http.StatusBadRequest)
}

// CHE-11864: non-admin agent callers can bind approved, non-widening workflows
// in the issue's project scope without per-issue admin decision cards, while
// widening, unapproved, cross-project, or review-weakening switches fail closed.
type che11864Fixture struct {
	projectID   string
	baseWF      IssueWorkflowResponse
	pilotWF     IssueWorkflowResponse
	memberUser  string
	agentID     string
	authorAgent string
	reviewAgent string
}

func newCHE11864Fixture(t *testing.T) che11864Fixture {
	t.Helper()
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	setWorkspaceSettings(t, `{"run_budget":{"mode":"block"}}`)
	createTestCustomStatus(t, "agent_review", "started")

	suffix := workflowTestSuffix()
	authorAgent := dbfx.Agent(t, "Author "+suffix, testRuntimeID)
	reviewAgent := dbfx.Agent(t, "Reviewer "+suffix, testRuntimeID)
	callerAgent := dbfx.Agent(t, "Coordinator "+suffix, testRuntimeID)
	memberUser := dbfx.User(t, "Agent Member "+suffix, "agent-member-"+suffix+"@example.com")
	dbfx.Member(t, testWorkspaceID, memberUser, "member")
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM member WHERE user_id = $1`, memberUser)
		testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, memberUser)
	})

	baseSteps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": callerAgent}},
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": authorAgent}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": reviewAgent}},
		{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}},
		{"status_key": "blocked"},
		{"status_key": "done"},
		{"status_key": "cancelled"},
	}
	pilotSteps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "author"}},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "reviewer"}},
		{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}},
		{"status_key": "blocked"},
		{"status_key": "done"},
		{"status_key": "cancelled"},
	}
	baseWF := createTestWorkflowSteps(t, "Base "+suffix, baseSteps)
	pilotWF := createTestWorkflowSteps(t, "Sticky Pilot "+suffix, pilotSteps)
	// Match real Default -> Sticky Owner Pilot: equal 25-run cap, pilot created later.
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25, run_budget_since = now() - interval '2 hours' WHERE id = $1`, baseWF.ID)
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25, run_budget_since = now() - interval '10 minutes' WHERE id = $1`, pilotWF.ID)

	projectID := createWorkflowTestProject(t, "CHE11864 Project "+suffix)
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": baseWF.ID}).Want(http.StatusOK)
	// Simulate an agent-led project (like Multica Sync) where the member lead check is false.
	dbfx.Exec(t, `UPDATE project SET lead_type = 'agent', lead_id = $2 WHERE id = $1`, projectID, callerAgent)

	return che11864Fixture{
		projectID:   projectID,
		baseWF:      baseWF,
		pilotWF:     pilotWF,
		memberUser:  memberUser,
		agentID:     callerAgent,
		authorAgent: authorAgent,
		reviewAgent: reviewAgent,
	}
}

func (f che11864Fixture) asAgent(req *http.Request) *http.Request {
	req.Header.Set("X-User-ID", f.memberUser)
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", f.agentID)
	return req
}

func (f che11864Fixture) setWorkflow(t *testing.T, issueID string, body map[string]any) *testutil.Response {
	t.Helper()
	req := withURLParam(f.asAgent(newRequest("PUT", "/api/issues/"+issueID+"/workflow", body)), "id", issueID)
	return testutil.Call(t, testHandler.SetIssueWorkflow, req)
}

func TestSetIssueWorkflowAgentNonWideningSucceedsAndAudits(t *testing.T) {
	f := newCHE11864Fixture(t)

	t.Run("fresh issue binds approved non-widening workflow without card and logs audit", func(t *testing.T) {
		issueID := dbfx.Issue(t, "bind pilot "+workflowTestSuffix(), testutil.Cols{"project_id": f.projectID, "status": "todo"})
		f.setWorkflow(t, issueID, map[string]any{"workflow_id": f.pilotWF.ID}).Want(http.StatusOK)

		if got := issueOverride(t, issueID); got != f.pilotWF.ID {
			t.Fatalf("override = %q, want %q", got, f.pilotWF.ID)
		}
		if got := pendingWorkflowSetActions(t, issueID); got != 0 {
			t.Fatalf("pending issue.workflow.set cards = %d, want 0", got)
		}

		var actorType, actorID string
		var detailsRaw []byte
		err := testPool.QueryRow(context.Background(),
			`SELECT COALESCE(actor_type,''), COALESCE(actor_id::text,''), details
			 FROM activity_log WHERE issue_id = $1 AND action = 'issue_workflow_changed'
			 ORDER BY created_at DESC LIMIT 1`, issueID).Scan(&actorType, &actorID, &detailsRaw)
		if err != nil {
			t.Fatalf("audit activity_log missing: %v", err)
		}
		if actorType != "agent" || actorID != f.agentID {
			t.Fatalf("activity actor = (%q, %q), want (agent, %q)", actorType, actorID, f.agentID)
		}
		var details map[string]string
		if err := json.Unmarshal(detailsRaw, &details); err != nil {
			t.Fatalf("unmarshal details: %v", err)
		}
		if details["to_workflow_id"] != f.pilotWF.ID || details["acting_agent_id"] != f.agentID {
			t.Fatalf("activity details = %+v, want to_workflow_id=%s acting_agent_id=%s", details, f.pilotWF.ID, f.agentID)
		}

		// Clearing override back to project workflow also works for non-admin agent.
		f.setWorkflow(t, issueID, map[string]any{"workflow_id": nil}).Want(http.StatusOK)
		if got := issueOverride(t, issueID); got != "" {
			t.Fatalf("override after clear = %q, want empty", got)
		}
	})

	t.Run("issue with prior runs preserves remaining budget balance across later run_budget_since", func(t *testing.T) {
		issueID := dbfx.Issue(t, "budget preserved "+workflowTestSuffix(), testutil.Cols{
			"project_id": f.projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": f.authorAgent,
		})
		// Record 3 completed tasks in the old window and materialize the ledger.
		for range 3 {
			taskID := dbfx.Task(t, f.authorAgent, testutil.Cols{
				"issue_id": issueID, "status": "completed", "runtime_id": testRuntimeID,
			})
			dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '30 minutes' WHERE id = $1`, taskID)
		}
		if _, err := service.OpenRunBudgetWindow(context.Background(), testHandler.Queries, util.MustParseUUID(issueID)); err != nil {
			t.Fatal(err)
		}
		beforeBal := dbfx.Count(t, `SELECT COALESCE(SUM(runs_delta), 0) FROM issue_run_budget_entry WHERE issue_id = $1`, issueID)
		if beforeBal != 22 {
			t.Fatalf("setup balance = %d, want 22", beforeBal)
		}

		f.setWorkflow(t, issueID, map[string]any{"workflow_id": f.pilotWF.ID}).Want(http.StatusOK)
		if _, err := service.OpenRunBudgetWindow(context.Background(), testHandler.Queries, util.MustParseUUID(issueID)); err != nil {
			t.Fatal(err)
		}
		afterBal := dbfx.Count(t, `SELECT COALESCE(SUM(runs_delta), 0) FROM issue_run_budget_entry WHERE issue_id = $1`, issueID)
		if afterBal != 22 {
			t.Fatalf("balance after non-widening switch = %d, want 22 (no free runs)", afterBal)
		}
	})

	t.Run("create issue with approved non-widening workflow succeeds for non-admin agent", func(t *testing.T) {
		req := f.asAgent(newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
			"title":       "agent create pilot " + workflowTestSuffix(),
			"project_id":  f.projectID,
			"workflow_id": f.pilotWF.ID,
			"status":      "todo",
		}))
		var created struct {
			ID         string  `json:"id"`
			WorkflowID *string `json:"workflow_id"`
		}
		testutil.Call(t, testHandler.CreateIssue, req).Want(http.StatusCreated).JSON(&created)
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, created.ID) })
		if created.WorkflowID == nil || *created.WorkflowID != f.pilotWF.ID {
			t.Fatalf("created workflow_id = %v, want %s", created.WorkflowID, f.pilotWF.ID)
		}
	})

	// CHE-11864 R1 F1: runtime-owner (workspace admin) task_token is the live X99 production path.
	t.Run("admin-owned task_token binds approved non-widening workflow without card and preserves balance", func(t *testing.T) {
		issueID := dbfx.Issue(t, "admin agent pilot "+workflowTestSuffix(), testutil.Cols{
			"project_id": f.projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": f.authorAgent,
		})
		for range 3 {
			taskID := dbfx.Task(t, f.authorAgent, testutil.Cols{
				"issue_id": issueID, "status": "completed", "runtime_id": testRuntimeID,
			})
			dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '30 minutes' WHERE id = $1`, taskID)
		}
		if _, err := service.OpenRunBudgetWindow(context.Background(), testHandler.Queries, util.MustParseUUID(issueID)); err != nil {
			t.Fatal(err)
		}
		beforeBal := dbfx.Count(t, `SELECT COALESCE(SUM(runs_delta), 0) FROM issue_run_budget_entry WHERE issue_id = $1`, issueID)
		if beforeBal != 22 {
			t.Fatalf("setup balance = %d, want 22", beforeBal)
		}

		req := withURLParam(newRequest("PUT", "/api/issues/"+issueID+"/workflow", map[string]any{"workflow_id": f.pilotWF.ID}), "id", issueID)
		req.Header.Set("X-User-ID", testUserID)
		req.Header.Set("X-Actor-Source", "task_token")
		req.Header.Set("X-Agent-ID", f.agentID)
		testutil.Call(t, testHandler.SetIssueWorkflow, req).Want(http.StatusOK)

		if got := issueOverride(t, issueID); got != f.pilotWF.ID {
			t.Fatalf("override = %q, want %q", got, f.pilotWF.ID)
		}
		if got := pendingWorkflowSetActions(t, issueID); got != 0 {
			t.Fatalf("pending issue.workflow.set cards = %d, want 0", got)
		}
		if _, err := service.OpenRunBudgetWindow(context.Background(), testHandler.Queries, util.MustParseUUID(issueID)); err != nil {
			t.Fatal(err)
		}
		afterBal := dbfx.Count(t, `SELECT COALESCE(SUM(runs_delta), 0) FROM issue_run_budget_entry WHERE issue_id = $1`, issueID)
		if afterBal != 22 {
			t.Fatalf("balance after admin-agent non-widening switch = %d, want 22 (no free runs)", afterBal)
		}
	})

	t.Run("admin-owned task_token creates issue with approved non-widening workflow without card", func(t *testing.T) {
		req := newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
			"title":       "admin agent create pilot " + workflowTestSuffix(),
			"project_id":  f.projectID,
			"workflow_id": f.pilotWF.ID,
			"status":      "todo",
		})
		req.Header.Set("X-User-ID", testUserID)
		req.Header.Set("X-Actor-Source", "task_token")
		req.Header.Set("X-Agent-ID", f.agentID)
		var created struct {
			ID         string  `json:"id"`
			WorkflowID *string `json:"workflow_id"`
		}
		testutil.Call(t, testHandler.CreateIssue, req).Want(http.StatusCreated).JSON(&created)
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, created.ID) })
		if created.WorkflowID == nil || *created.WorkflowID != f.pilotWF.ID {
			t.Fatalf("created workflow_id = %v, want %s", created.WorkflowID, f.pilotWF.ID)
		}
		if got := pendingWorkflowSetActions(t, created.ID); got != 0 {
			t.Fatalf("pending issue.workflow.set cards = %d, want 0", got)
		}
	})

	// CHE-11864 R1 F2: interactive admin switch keeps prior fresh-window behavior.
	t.Run("interactive admin switch keeps prior fresh budget window behavior", func(t *testing.T) {
		issueID := dbfx.Issue(t, "interactive fresh window "+workflowTestSuffix(), testutil.Cols{
			"project_id": f.projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": f.authorAgent,
		})
		for range 3 {
			taskID := dbfx.Task(t, f.authorAgent, testutil.Cols{
				"issue_id": issueID, "status": "completed", "runtime_id": testRuntimeID,
			})
			dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '30 minutes' WHERE id = $1`, taskID)
		}
		if _, err := service.OpenRunBudgetWindow(context.Background(), testHandler.Queries, util.MustParseUUID(issueID)); err != nil {
			t.Fatal(err)
		}
		putIssueWorkflow(t, issueID, f.pilotWF.ID).Want(http.StatusOK)
		if _, err := service.OpenRunBudgetWindow(context.Background(), testHandler.Queries, util.MustParseUUID(issueID)); err != nil {
			t.Fatal(err)
		}
		afterBal := dbfx.Count(t, `SELECT COALESCE(SUM(runs_delta), 0) FROM issue_run_budget_entry WHERE issue_id = $1`, issueID)
		if afterBal != 47 {
			t.Fatalf("interactive switch balance = %d, want 47 (fresh window preserved)", afterBal)
		}
	})
}

func TestSetIssueWorkflowAgentNonWideningRefusals(t *testing.T) {
	f := newCHE11864Fixture(t)
	suffix := workflowTestSuffix()

	validSteps := func() []map[string]any {
		return []map[string]any{
			{"status_key": "backlog"},
			{"status_key": "todo", "handler": map[string]any{"type": "author"}},
			{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": f.authorAgent}},
			{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": f.reviewAgent}},
			{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}},
			{"status_key": "blocked"},
			{"status_key": "done"},
			{"status_key": "cancelled"},
		}
	}

	// 1. Widening run cap (50 > 25)
	wideCapWF := createTestWorkflowSteps(t, "Wide Cap "+suffix, validSteps())
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 50, run_budget_since = now() - interval '3 hours' WHERE id = $1`, wideCapWF.ID)

	// 2. Drops human in_review
	noInReviewWF := createTestWorkflowSteps(t, "No InReview "+suffix, []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": f.authorAgent}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": f.reviewAgent}},
		{"status_key": "blocked"},
		{"status_key": "done"},
		{"status_key": "cancelled"},
	})
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25 WHERE id = $1`, noInReviewWF.ID)

	// 3. Replaces human in_review with agent handler
	agentInReviewWF := createTestWorkflowSteps(t, "Agent InReview "+suffix, []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": f.authorAgent}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": f.reviewAgent}},
		{"status_key": "in_review", "handler": map[string]any{"type": "agent", "id": f.authorAgent}},
		{"status_key": "blocked"},
		{"status_key": "done"},
		{"status_key": "cancelled"},
	})
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25 WHERE id = $1`, agentInReviewWF.ID)

	// 4. Weakens cross-lab review (self-review agent == authorAgent)
	selfReviewWF := createTestWorkflowSteps(t, "Self Review "+suffix, []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": f.authorAgent}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": f.authorAgent}},
		{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}},
		{"status_key": "blocked"},
		{"status_key": "done"},
		{"status_key": "cancelled"},
	})
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25 WHERE id = $1`, selfReviewWF.ID)

	// 5. Unapproved workflow (created by non-admin memberUser; role handlers avoid private-agent ownership checks)
	memberSteps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "author"}},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "reviewer"}},
		{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}},
		{"status_key": "blocked"},
		{"status_key": "done"},
		{"status_key": "cancelled"},
	}
	var unapprovedID string
	reqCreateWF := newRequest("POST", "/api/issue-workflows?workspace_id="+testWorkspaceID, map[string]any{
		"name":  "Member Unapproved " + suffix,
		"steps": memberSteps,
	})
	reqCreateWF.Header.Set("X-User-ID", f.memberUser)
	reqCreateWF.Header.Set("X-Actor-Source", "interactive_jwt")
	var unapprovedResp IssueWorkflowResponse
	testutil.Call(t, testHandler.CreateIssueWorkflow, reqCreateWF).Want(http.StatusCreated).JSON(&unapprovedResp)
	unapprovedID = unapprovedResp.ID
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue_workflow WHERE id = $1`, unapprovedID) })
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25 WHERE id = $1`, unapprovedID)

	// 6. Cross-project workflow (scoped exclusively to otherProject)
	otherProject := createWorkflowTestProject(t, "Other Project "+suffix)
	otherProjWF := createTestWorkflowSteps(t, "Other Proj WF "+suffix, validSteps())
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25 WHERE id = $1`, otherProjWF.ID)
	setProjectWorkflow(t, otherProject, map[string]any{"workflow_id": otherProjWF.ID}).Want(http.StatusOK)

	// 7. Quick workflow (de-escalation into Quick)
	quickWF := createTestWorkflowSteps(t, "Quick", validSteps())
	dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25 WHERE id = $1`, quickWF.ID)

	cases := []struct {
		name       string
		workflowID string
	}{
		{"widening cap", wideCapWF.ID},
		{"drops human in_review", noInReviewWF.ID},
		{"non-human in_review", agentInReviewWF.ID},
		{"weakens cross-lab review", selfReviewWF.ID},
		{"unapproved member workflow", unapprovedID},
		{"cross-project scoped workflow", otherProjWF.ID},
		{"quick workflow", quickWF.ID},
	}

	for _, tc := range cases {
		t.Run("SetIssueWorkflow/"+tc.name, func(t *testing.T) {
			issueID := dbfx.Issue(t, "refuse "+tc.name+" "+suffix, testutil.Cols{"project_id": f.projectID, "status": "todo"})
			f.setWorkflow(t, issueID, map[string]any{"workflow_id": tc.workflowID}).Want(http.StatusForbidden)
			if got := issueOverride(t, issueID); got != "" {
				t.Fatalf("refused switch wrote override %q", got)
			}
			if got := pendingWorkflowSetActions(t, issueID); got != 0 {
				t.Fatalf("non-admin agent opened %d cards", got)
			}
		})
		t.Run("CreateIssue/"+tc.name, func(t *testing.T) {
			req := f.asAgent(newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
				"title":       "refuse create " + tc.name + " " + suffix,
				"project_id":  f.projectID,
				"workflow_id": tc.workflowID,
				"status":      "todo",
			}))
			testutil.Call(t, testHandler.CreateIssue, req).Want(http.StatusForbidden)
		})
	}
}

func TestSetIssueWorkflowExistingGuardsIntactForAgents(t *testing.T) {
	f := newCHE11864Fixture(t)

	t.Run("live task refused with 409", func(t *testing.T) {
		issueID := dbfx.Issue(t, "live task "+workflowTestSuffix(), testutil.Cols{"project_id": f.projectID, "status": "todo"})
		taskInState(t, f.agentID, issueID, "running")
		if code := f.setWorkflow(t, issueID, map[string]any{"workflow_id": f.pilotWF.ID}).Want(http.StatusConflict).Map()["code"]; code != "issue_has_live_task" {
			t.Fatalf("code = %v, want issue_has_live_task", code)
		}
	})

	t.Run("invalid status refused with 400", func(t *testing.T) {
		customKey := "only_base_" + workflowTestSuffix()
		createTestCustomStatus(t, customKey, "started")
		baseWithCustom := createTestWorkflowSteps(t, "Base Custom "+workflowTestSuffix(), []map[string]any{
			{"status_key": "backlog"},
			{"status_key": "todo"},
			{"status_key": customKey},
			{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": f.reviewAgent}},
			{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}},
			{"status_key": "blocked"},
			{"status_key": "done"},
			{"status_key": "cancelled"},
		})
		dbfx.Exec(t, `UPDATE issue_workflow SET max_runs_per_issue = 25 WHERE id = $1`, baseWithCustom.ID)
		setProjectWorkflow(t, f.projectID, map[string]any{"workflow_id": baseWithCustom.ID}).Want(http.StatusOK)

		issueID := dbfx.Issue(t, "invalid status "+workflowTestSuffix(), testutil.Cols{"project_id": f.projectID, "status": customKey})
		f.setWorkflow(t, issueID, map[string]any{"workflow_id": f.pilotWF.ID}).Want(http.StatusBadRequest)
	})

	t.Run("expected_revision CAS enforced", func(t *testing.T) {
		issueID := dbfx.Issue(t, "cas "+workflowTestSuffix(), testutil.Cols{"project_id": f.projectID, "status": "todo"})
		var rev int64
		dbfx.QueryRow(t, `SELECT revision FROM issue WHERE id = $1`, issueID).Scan(&rev)
		if code := f.setWorkflow(t, issueID, map[string]any{"workflow_id": f.pilotWF.ID, "expected_revision": rev + 5}).Want(http.StatusConflict).Map()["code"]; code != "revision_conflict" {
			t.Fatalf("code = %v, want revision_conflict", code)
		}
	})
}
