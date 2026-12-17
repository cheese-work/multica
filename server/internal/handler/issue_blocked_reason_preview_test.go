package handler

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-13188: the handoff confirmation of a coded move to blocked names the
// handler the write resolves, so the previewed binding is not stale.

func getBlockedReasonPreview(t *testing.T, issueID string, q url.Values) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest("GET", "/api/issues/"+issueID+"/workflow-handoff?"+q.Encode(), nil), "id", issueID)
	return testutil.Call(t, testHandler.PreviewWorkflowHandoff, req)
}

func previewBindingFor(p WorkflowHandoffPreviewResponse) map[string]any {
	return map[string]any{
		"previous_assignee_type": p.PreviousAssigneeType,
		"previous_assignee_id":   p.PreviousAssigneeID,
		"handler_type":           p.HandlerType,
		"handler_id":             p.HandlerID,
	}
}

// human routes to need_decision, whose handler differs from the blocked step's:
// the preview must follow the route, and the write bound to it must apply.
func TestBlockedReasonPreview_NamesTheRoutedHandlerAndTheWriteApplies(t *testing.T) {
	seedTestCatalog(t)
	createTestCustomStatus(t, "need_decision", "started")
	owner := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	blockedHandler := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	decisionHandler := reviewerAgent(t, "codex", "gpt-5.5")
	projectID := createWorkflowTestProject(t, "Preview project "+workflowTestSuffix())
	setColumnHandoff(t, projectID, "blocked", handToAgent(blockedHandler, "Recover.")).Want(http.StatusOK)
	setColumnHandoff(t, projectID, "need_decision", handToAgent(decisionHandler, "Decide.")).Want(http.StatusOK)
	issue := dbfx.Issue(t, "reason-preview "+workflowTestSuffix(), testutil.Cols{
		"project_id": projectID, "status": "in_progress", "assignee_type": "agent", "assignee_id": owner,
	})

	var nominal, coded WorkflowHandoffPreviewResponse
	getBlockedReasonPreview(t, issue, url.Values{"status": {"blocked"}}).Want(http.StatusOK).JSON(&nominal)
	getBlockedReasonPreview(t, issue, url.Values{"status": {"blocked"}, "reason_code": {"human"}}).Want(http.StatusOK).JSON(&coded)
	if nominal.HandlerID != blockedHandler || nominal.ToStatus != "blocked" {
		t.Fatalf("nominal preview = %+v, want the blocked step handler %s", nominal, blockedHandler)
	}
	if coded.HandlerID != decisionHandler || coded.ToStatus != "need_decision" {
		t.Fatalf("coded preview = %+v, want need_decision for %s", coded, decisionHandler)
	}

	// The write assigns the decision handler without a run, so the preview says so and sends no brief.
	if !coded.RunSuppressed || coded.Brief != "" || nominal.RunSuppressed {
		t.Fatalf("run_suppressed = nominal %v, coded %v (brief %q), want only the coded route suppressed with no brief", nominal.RunSuppressed, coded.RunSuppressed, coded.Brief)
	}

	// The nominal binding no longer fits the routed write: that was the 409.
	stale := updateIssueForTest(t, issue, map[string]any{
		"status": "blocked", "reason_code": "human", "suppress_run": true, "handoff_preview": previewBindingFor(nominal),
	}).Want(http.StatusConflict)
	if !strings.Contains(stale.Body.String(), "stale_preview") {
		t.Fatalf("body = %s, want stale_preview", stale.Body.String())
	}

	updateIssueForTest(t, issue, map[string]any{
		"status": "blocked", "reason_code": "human", "suppress_run": true, "handoff_preview": previewBindingFor(coded),
	}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issue); status != "need_decision" || typ != "agent" || id != decisionHandler {
		t.Fatalf("issue = (%s, %s, %s), want need_decision assigned to %s", status, typ, id, decisionHandler)
	}
}

// A refusal the write would give is the preview's answer, before anything is confirmed.
func TestBlockedReasonPreview_RefusesWhatTheWriteRefuses(t *testing.T) {
	seedTestCatalog(t)
	issue := dbfx.Issue(t, "reason-preview-refused", testutil.Cols{"status": "in_progress"})
	for _, tc := range []struct {
		name string
		q    url.Values
		want string
	}{
		{"unknown code", url.Values{"status": {"blocked"}, "reason_code": {"bogus"}}, "reason_code must be one of"},
		{"dependency without a ref", url.Values{"status": {"blocked"}, "reason_code": {"dependency"}}, "blocked_on"},
		{"dependency with a malformed ref", url.Values{"status": {"blocked"}, "reason_code": {"dependency"}, "blocked_on": {"nope"}}, "blocked_on must be one of"},
		{"code on another status", url.Values{"status": {"in_review"}, "reason_code": {"other"}}, "only accepted on a move to blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := getBlockedReasonPreview(t, issue, tc.q).Want(http.StatusBadRequest)
			if !strings.Contains(resp.Body.String(), tc.want) {
				t.Fatalf("body = %s, want %q", resp.Body.String(), tc.want)
			}
		})
	}
}

// A preview without a code reads as before.
func TestBlockedReasonPreview_NoCodeIsTheNominalPreview(t *testing.T) {
	seedTestCatalog(t)
	issue := dbfx.Issue(t, "reason-preview-none", testutil.Cols{"status": "in_progress"})
	var got WorkflowHandoffPreviewResponse
	getBlockedReasonPreview(t, issue, url.Values{"status": {"blocked"}}).Want(http.StatusOK).JSON(&got)
	if got.ToStatus != "blocked" || got.Handoff {
		t.Fatalf("preview = %+v, want a plain move to blocked", got)
	}
}
