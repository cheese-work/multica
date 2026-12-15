package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12848: turning on route_by_instructions (#Step soft routing) must not
// silently clear or bypass a step's fixed routes. A write that names both a
// fixed next/back status and route_by_instructions is refused, and guarded
// edges and entry gates survive a routing write.

func TestRouteByInstructionsConflictMessage(t *testing.T) {
	yes, no := true, false
	for name, tc := range map[string]struct {
		sent       *bool
		next, back string
		wantMsg    string
	}{
		"omitted":      {nil, "done", "x", ""},
		"explicit off": {&no, "done", "x", ""},
		"on, no fixed": {&yes, "", " ", ""},
		"on, next":     {&yes, "done", "", "next_status_key"},
		"on, back":     {&yes, "", "in_progress", "back_status_key"},
		"on, both":     {&yes, "done", "in_progress", "next_status_key and back_status_key"},
	} {
		got := routeByInstructionsConflict("in_review", tc.sent, tc.next, tc.back)
		if (tc.wantMsg == "") != (got == "") || !strings.Contains(got, tc.wantMsg) {
			t.Errorf("%s: routeByInstructionsConflict = %q, want mention of %q", name, got, tc.wantMsg)
		}
	}
}

func TestRoutingWriteRefusesFixedRoutesAndKeepsStoredGates(t *testing.T) {
	seedTestCatalog(t)
	agentID := seededReadyAgentID(t)
	wf := createTestWorkflow(t, "Route gates "+workflowTestSuffix(), "in_progress", "in_review")

	// A fixed route first.
	setWorkflowHandoff(t, wf.ID, "in_review", map[string]any{
		"handler": map[string]any{"type": "agent", "id": agentID}, "next_status_key": "done", "back_status_key": "in_progress",
	}).Want(http.StatusOK)

	// Asking for routing by instructions beside the fixed routes is refused.
	resp := setWorkflowHandoff(t, wf.ID, "in_review", map[string]any{
		"handler": map[string]any{"type": "agent", "id": agentID}, "next_status_key": "done", "back_status_key": "in_progress",
		"route_by_instructions": true,
	}).Want(http.StatusBadRequest)
	if !strings.Contains(resp.Text(), "route_by_instructions") {
		t.Fatalf("refusal does not name the conflict: %s", resp.Text())
	}
	// Same through the whole-workflow write.
	steps := statusSteps("backlog", "in_progress", "in_review", "blocked")
	for _, s := range steps {
		if s["status_key"] == "in_review" {
			s["handler"] = map[string]any{"type": "agent", "id": agentID}
			s["next_status_key"] = "done"
			s["route_by_instructions"] = true
		}
	}
	testutil.Call(t, testHandler.UpdateIssueWorkflow, withURLParam(
		workflowRequest("PUT", "/api/issue-workflows/"+wf.ID, map[string]any{"steps": steps}), "id", wf.ID)).Want(http.StatusBadRequest)

	// The refused writes changed nothing: the fixed routes are still stored.
	var saved IssueWorkflowResponse
	setWorkflowHandoff(t, wf.ID, "in_review", map[string]any{
		"handler": map[string]any{"type": "agent", "id": agentID}, "next_status_key": "done", "back_status_key": "in_progress",
	}).Want(http.StatusOK).JSON(&saved)
	for _, s := range saved.Steps {
		if s.StatusKey == "in_review" && (s.NextStatusKey != "done" || s.BackStatusKey != "in_progress" ||
			(s.RouteByInstructions != nil && *s.RouteByInstructions)) {
			t.Fatalf("fixed routes changed by a refused write: %+v", s)
		}
	}

	// Routing on with the fixed routes cleared explicitly is accepted. A reused
	// response would keep the old routes the new one omits.
	saved = IssueWorkflowResponse{}
	setWorkflowHandoff(t, wf.ID, "in_review", map[string]any{
		"handler": map[string]any{"type": "agent", "id": agentID}, "route_by_instructions": true,
	}).Want(http.StatusOK).JSON(&saved)
	for _, s := range saved.Steps {
		if s.StatusKey == "in_review" && (s.RouteByInstructions == nil || !*s.RouteByInstructions || s.NextStatusKey != "" || s.BackStatusKey != "") {
			t.Fatalf("routing write = %+v", s)
		}
	}
}
