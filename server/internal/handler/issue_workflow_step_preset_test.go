package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// Step presets (CHE-11420) are kept by every whole-workflow write, not only by
// the single-handoff save (CHE-11421 review finding 1).

// presetSteps is a workflow whose todo and in_progress steps name presets.
func presetSteps(triage, build string) []map[string]any {
	steps := statusSteps("backlog", "todo", "in_progress", "blocked")
	steps[1]["handler"] = map[string]any{"type": "author", "preset": triage}
	steps[2]["handler"] = map[string]any{"type": "reviewer", "preset": build}
	return steps
}

func stepPresets(steps []IssueWorkflowStepPayload) map[string]string {
	out := map[string]string{}
	for _, s := range steps {
		if s.Handler.Preset != "" {
			out[s.StatusKey] = s.Handler.Preset
		}
	}
	return out
}

func wantStepPresets(t *testing.T, what string, steps []IssueWorkflowStepPayload, want map[string]string) {
	t.Helper()
	got := stepPresets(steps)
	if len(got) != len(want) {
		t.Fatalf("%s: presets = %v, want %v", what, got, want)
	}
	for key, preset := range want {
		if got[key] != preset {
			t.Fatalf("%s: presets = %v, want %v", what, got, want)
		}
	}
}

// resolveStepInputs is shared by workflow create, workflow update and the
// governed workflow.steps.set action; it must copy the handler's preset.
func TestResolveStepInputsKeepsHandlerPreset(t *testing.T) {
	inputs := []IssueWorkflowStepInput{
		{StatusKey: "todo", Handler: &IssueWorkflowHandlerPayload{Type: "author", Preset: "pilot-triage"}},
		{StatusKey: "in_progress", Handler: &IssueWorkflowHandlerPayload{Type: "author"}},
	}
	steps, _, msg, err := resolveStepInputs(context.Background(), nil, pgtype.UUID{}, inputs, false, nil)
	if err != nil || msg != "" {
		t.Fatalf("resolveStepInputs: msg=%q err=%v", msg, err)
	}
	if got := steps[0].Handler.Preset; got != "pilot-triage" {
		t.Fatalf("todo preset = %q, want pilot-triage", got)
	}
	if got := steps[1].Handler.Preset; got != "" {
		t.Fatalf("in_progress preset = %q, want none (no preset given)", got)
	}
}

// Create and a whole-steps update both read the presets back from storage.
func TestWorkflowStepPresetsSurviveCreateAndUpdate(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	wf := createTestWorkflowSteps(t, "Step presets "+workflowTestSuffix(), presetSteps("pilot-triage", "pilot-review"))
	wantStepPresets(t, "create response", wf.Steps, map[string]string{"todo": "pilot-triage", "in_progress": "pilot-review"})

	get := func() IssueWorkflowResponse {
		t.Helper()
		var out IssueWorkflowResponse
		testutil.Call(t, testHandler.GetIssueWorkflow, withURLParam(workflowRequest("GET", "/api/issue-workflows/"+wf.ID, nil), "id", wf.ID)).
			Want(http.StatusOK).JSON(&out)
		return out
	}
	wantStepPresets(t, "readback after create", get().Steps, map[string]string{"todo": "pilot-triage", "in_progress": "pilot-review"})

	patchWorkflow(t, wf.ID, map[string]any{"steps": presetSteps("pilot-deep", "")}).Want(http.StatusOK)
	wantStepPresets(t, "readback after update", get().Steps, map[string]string{"todo": "pilot-deep"})
}
