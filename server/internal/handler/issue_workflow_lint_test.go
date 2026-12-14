package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// Workflow lint API (CHE-3658).

func lintOne(t *testing.T, workflowID string) WorkflowLintResponse {
	t.Helper()
	req := withURLParam(workflowRequest("GET", "/api/issue-workflows/"+workflowID+"/lint", nil), "id", workflowID)
	var out WorkflowLintResponse
	testutil.Call(t, testHandler.LintIssueWorkflow, req).Want(http.StatusOK).JSON(&out)
	return out
}

func lintRule(r WorkflowLintResponse, rule, step string) bool {
	for _, f := range r.Findings {
		if f.Rule == rule && f.Step == step {
			return true
		}
	}
	return false
}

func TestLintIssueWorkflowReadsInstructionsAgainstCatalog(t *testing.T) {
	seedTestCatalog(t)
	agentID := seededReadyAgentID(t)
	// The workflow has no in_review step, so "In review" is a catalog status it does not define.
	wf := createTestWorkflow(t, "Lint instructions "+workflowTestSuffix(), "in_progress")
	setWorkflowHandoff(t, wf.ID, "in_progress", handToAgent(agentID, "Build it, then move this issue to In review.")).Want(http.StatusOK)

	got := lintOne(t, wf.ID)
	if got.WorkflowID != wf.ID || !lintRule(got, "WF009", "in_progress") {
		t.Fatalf("want WF009@in_progress for %s, got %+v", wf.ID, got)
	}
	if got.Warnings == 0 {
		t.Fatalf("WF009 is a warning and must be counted: %+v", got)
	}
}

func TestLintIssueWorkflowsCoversTheWorkspace(t *testing.T) {
	seedTestCatalog(t)
	wf := createTestWorkflow(t, "Lint all "+workflowTestSuffix(), "in_progress")
	req := workflowRequest("GET", "/api/issue-workflows/lint", nil)
	var out struct {
		Workflows []WorkflowLintResponse `json:"workflows"`
		Total     int                    `json:"total"`
	}
	testutil.Call(t, testHandler.LintIssueWorkflows, req).Want(http.StatusOK).JSON(&out)
	if out.Total != len(out.Workflows) {
		t.Fatalf("total %d != %d workflows", out.Total, len(out.Workflows))
	}
	for _, w := range out.Workflows {
		if w.WorkflowID == wf.ID {
			if w.Findings == nil {
				t.Fatal("findings must be a list, not null")
			}
			return
		}
	}
	t.Fatalf("workflow %s missing from lint-all", wf.ID)
}

func TestLintIssueWorkflowUnknownIDIs404(t *testing.T) {
	id := "00000000-0000-0000-0000-000000000001"
	req := withURLParam(workflowRequest("GET", "/api/issue-workflows/"+id+"/lint", nil), "id", id)
	testutil.Call(t, testHandler.LintIssueWorkflow, req).Want(http.StatusNotFound)
}

// WF016 on the lint route (CHE-12607): a sub-workflow step names a workflow
// that is live, paused (its only handler agent has scheduling paused) or
// retired (its only handler agent is archived). The state is read from the
// database, not assumed.
func TestLintIssueWorkflowFlagsRetiredAndPausedSubWorkflow(t *testing.T) {
	seedTestCatalog(t)
	agentID := createHandlerTestAgent(t, "WF016 child agent "+workflowTestSuffix(), nil)
	child := createTestWorkflow(t, "Lint child "+workflowTestSuffix(), "in_progress")
	setWorkflowHandoff(t, child.ID, "in_progress", handToAgent(agentID, "Build it.")).Want(http.StatusOK)
	parent := createTestWorkflowSteps(t, "Lint parent "+workflowTestSuffix(), subWorkflowSteps(child.ID, 1))

	if got := lintOne(t, parent.ID); lintRule(got, "WF016", "in_progress") {
		t.Fatalf("a live sub-workflow raised WF016: %+v", got.Findings)
	}

	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, agentID)
	got := lintOne(t, parent.ID)
	if !lintRule(got, "WF016", "in_progress") {
		t.Fatalf("a paused sub-workflow raised no WF016: %+v", got.Findings)
	}
	for _, f := range got.Findings {
		if f.Rule == "WF016" && f.Level != "warning" {
			t.Errorf("paused sub-workflow level = %s, want warning", f.Level)
		}
	}

	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = NULL, archived_at = now(), archived_by = $2 WHERE id = $1`, agentID, testUserID)
	got = lintOne(t, parent.ID)
	if !lintRule(got, "WF016", "in_progress") {
		t.Fatalf("a retired sub-workflow raised no WF016: %+v", got.Findings)
	}
	for _, f := range got.Findings {
		if f.Rule == "WF016" && f.Level != "error" {
			t.Errorf("retired sub-workflow level = %s, want error", f.Level)
		}
	}
}

// WF016 must not call a runnable sub-workflow retired (CHE-12607): its only
// concrete handler agent is archived, but another step hands to the issue's
// author, who resolves at run time and can run it.
func TestLintIssueWorkflowKeepsSubWorkflowWithAuthorHandlerLive(t *testing.T) {
	seedTestCatalog(t)
	agentID := createHandlerTestAgent(t, "WF016 mixed agent "+workflowTestSuffix(), nil)
	child := createTestWorkflow(t, "Lint mixed child "+workflowTestSuffix(), "in_progress", "in_review")
	setWorkflowHandoff(t, child.ID, "in_progress", handToAgent(agentID, "Build it.")).Want(http.StatusOK)
	setWorkflowHandoff(t, child.ID, "in_review", map[string]any{
		"handler": map[string]any{"type": "author"}, "instructions": "Fix the review findings.",
	}).Want(http.StatusOK)
	parent := createTestWorkflowSteps(t, "Lint mixed parent "+workflowTestSuffix(), subWorkflowSteps(child.ID, 1))

	dbfx.Exec(t, `UPDATE agent SET archived_at = now(), archived_by = $2 WHERE id = $1`, agentID, testUserID)
	if got := lintOne(t, parent.ID); lintRule(got, "WF016", "in_progress") {
		t.Fatalf("a sub-workflow with an author handler raised WF016: %+v", got.Findings)
	}
}
