package handler

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// workingAgentsFacetValues returns the working_agents facet values keyed by
// agent id, including the optional per-agent breakdown.
func workingAgentsFacetValues(
	t *testing.T,
	request *http.Request,
) map[string]issueTableFacetValueResponse {
	t.Helper()

	var response issueTableFacetsResponse
	testutil.Call(t, testHandler.ListIssueTableFacets, request).Want(http.StatusOK).JSON(&response)
	values := map[string]issueTableFacetValueResponse{}
	for _, facet := range response.Facets {
		if facet.Kind != "working_agents" {
			continue
		}
		for _, value := range facet.Values {
			values[value.Key] = value
		}
	}
	return values
}

// CHE-12151. The popover must say where each active agent runs. The breakdown
// is grouped from the same scoped running tasks as the count, so it can never
// disagree with the row the chip count leaves behind.
func TestIssueTableWorkingAgentsFacetBreakdown(t *testing.T) {
	projectID := dbfx.Project(t, "breakdown project")
	otherProjectID := dbfx.Project(t, "breakdown other project")
	inScope := func(title string) string {
		return dbfx.Issue(t, title, testutil.Cols{"project_id": projectID})
	}
	rtA := dbfx.Runtime(t, "breakdown-rt-a", testutil.Cols{"device_info": "host-a"})
	rtB := dbfx.Runtime(t, "breakdown-rt-b", testutil.Cols{
		"device_info": "host-b", "custom_name": "rt-b-custom",
	})
	rtBare := dbfx.Runtime(t, "breakdown-rt-bare")
	agentID := dbfx.Agent(t, "breakdown agent", "", testutil.Cols{"model": "agent-model"})
	soloID := dbfx.Agent(t, "breakdown solo agent", "")

	running := func(agent, runtime, issue string, over testutil.Cols) {
		t.Helper()
		cols := testutil.Cols{"runtime_id": runtime, "issue_id": issue, "status": "running"}
		for k, v := range over {
			cols[k] = v
		}
		dbfx.Task(t, agent, cols)
	}
	// Two runs share one tuple: applied model wins over claimed once reported.
	running(agentID, rtA, inScope("breakdown a1"), testutil.Cols{
		"applied_model": "model-x", "applied_reported_at": testutil.Raw("now()"),
		"claimed_model": "model-ignored", "preset_name": "quick",
	})
	running(agentID, rtA, inScope("breakdown a2"), testutil.Cols{
		"applied_model": "model-x", "applied_reported_at": testutil.Raw("now()"),
		"preset_name": "quick",
	})
	// An unreported applied model is not trusted; claimed model is used and a
	// missing preset reads as "default". Runtime custom name beats name.
	running(agentID, rtB, inScope("breakdown b1"), testutil.Cols{
		"applied_model": "model-unreported", "claimed_model": "model-claimed",
	})
	// Nothing claimed: fall back to the agent's configured model. A runtime
	// without device info leaves the host empty instead of guessing.
	running(agentID, rtBare, inScope("breakdown c1"), nil)
	// The same agent running in another project must not leak into the
	// project-scoped breakdown.
	running(agentID, rtB, dbfx.Issue(t, "breakdown outside", testutil.Cols{"project_id": otherProjectID}), testutil.Cols{
		"claimed_model": "model-leak",
	})
	// An agent with no model anywhere reports an empty model, never a guess.
	running(soloID, rtA, inScope("breakdown solo"), nil)

	scope := map[string]any{"kind": "project", "project_id": projectID}
	values := workingAgentsFacetValues(t, workingAgentsFacetRequest(scope, nil))

	got, ok := values[agentID]
	if !ok {
		t.Fatalf("agent %s missing from facet: %+v", agentID, values)
	}
	if got.Count != 4 {
		t.Errorf("count = %d, want 4 in-scope runs", got.Count)
	}
	want := []issueTableWorkingAgentBreakdown{
		{HostName: "host-a", RuntimeName: "breakdown-rt-a", Model: "model-x", PresetName: "quick", Count: 2},
		{HostName: "", RuntimeName: "breakdown-rt-bare", Model: "agent-model", PresetName: "default", Count: 1},
		{HostName: "host-b", RuntimeName: "rt-b-custom", Model: "model-claimed", PresetName: "default", Count: 1},
	}
	if !reflect.DeepEqual(got.Breakdown, want) {
		t.Errorf("breakdown = %+v, want %+v", got.Breakdown, want)
	}
	var sum int64
	for _, entry := range got.Breakdown {
		sum += entry.Count
	}
	if sum != got.Count {
		t.Errorf("breakdown counts sum to %d, want facet count %d", sum, got.Count)
	}

	solo := values[soloID]
	wantSolo := []issueTableWorkingAgentBreakdown{
		{HostName: "host-a", RuntimeName: "breakdown-rt-a", Model: "", PresetName: "default", Count: 1},
	}
	if !reflect.DeepEqual(solo.Breakdown, wantSolo) {
		t.Errorf("solo breakdown = %+v, want %+v", solo.Breakdown, wantSolo)
	}

	// Widening the scope brings the other project's run in, and only then.
	all := workingAgentsFacetValues(t, workingAgentsFacetRequest(map[string]any{"kind": "workspace"}, nil))
	if got := all[agentID].Count; got != 5 {
		t.Errorf("workspace count = %d, want 5", got)
	}
}
