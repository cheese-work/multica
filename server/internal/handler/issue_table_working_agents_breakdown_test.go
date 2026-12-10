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

// CHE-12151. The breakdown must never carry a tuple the count excludes: DM
// (chat session), autopilot and issue-less runs are not surface work, and an
// agent the viewer may not see is absent from the facet, breakdown included.
func TestIssueTableWorkingAgentsFacetBreakdownExcludesHiddenWork(t *testing.T) {
	projectID := dbfx.Project(t, "breakdown hidden project")
	issueID := dbfx.Issue(t, "breakdown hidden issue", testutil.Cols{"project_id": projectID})
	rt := dbfx.Runtime(t, "breakdown-hidden-rt", testutil.Cols{"device_info": "host-a"})
	memberID := dbfx.User(t, "breakdown member", "breakdown-member@multica.test")
	dbfx.Member(t, testWorkspaceID, memberID, "member")
	ownedID := dbfx.Agent(t, "breakdown owned agent", "", testutil.Cols{"owner_id": memberID})
	privateID := dbfx.Agent(t, "breakdown private agent", "")

	runningOn := func(agent, issue string, over testutil.Cols) {
		t.Helper()
		cols := testutil.Cols{"runtime_id": rt, "issue_id": issue, "status": "running", "claimed_model": "model-x"}
		for k, v := range over {
			cols[k] = v
		}
		dbfx.Task(t, agent, cols)
	}
	// One counted run on a project issue.
	runningOn(ownedID, issueID, nil)
	// A DM run for the same agent: chat tasks have no issue and one active
	// task per chat session.
	chatID := dbfx.ChatSession(t, ownedID)
	dbfx.Task(t, ownedID, testutil.Cols{
		"runtime_id": rt, "status": "running", "chat_session_id": chatID,
		"claimed_model": "model-dm", "preset_name": "dm-preset",
	})
	// An autopilot run and a run with no issue.
	autopilotID := insertListTestAutopilot(t, ownedID, "breakdown-hidden-autopilot")
	runID := dbfx.Insert(t, "autopilot_run", testutil.Cols{
		"autopilot_id": autopilotID, "source": "manual", "status": "running",
	})
	dbfx.Task(t, ownedID, testutil.Cols{
		"runtime_id": rt, "status": "running", "autopilot_run_id": runID,
		"claimed_model": "model-autopilot", "preset_name": "autopilot-preset",
	})
	dbfx.Task(t, ownedID, testutil.Cols{
		"runtime_id": rt, "status": "running",
		"claimed_model": "model-no-issue", "preset_name": "no-issue-preset",
	})
	// An agent the member may not see, running on the very same issue.
	runningOn(privateID, issueID, testutil.Cols{"claimed_model": "model-private"})

	scope := map[string]any{"kind": "project", "project_id": projectID}
	req := workingAgentsFacetRequest(scope, nil)
	req.Header.Set("X-User-ID", memberID)
	values := workingAgentsFacetValues(t, req)

	if _, leaked := values[privateID]; leaked {
		t.Errorf("agent hidden from the member appeared in the facet: %+v", values[privateID])
	}
	got, ok := values[ownedID]
	if !ok {
		t.Fatalf("owned agent missing from facet: %+v", values)
	}
	want := []issueTableWorkingAgentBreakdown{
		{HostName: "host-a", RuntimeName: "breakdown-hidden-rt", Model: "model-x", PresetName: "default", Count: 1},
	}
	if got.Count != 1 || !reflect.DeepEqual(got.Breakdown, want) {
		t.Errorf("owned agent: count = %d, breakdown = %+v; want count 1, breakdown %+v (DM, autopilot and issue-less runs excluded)", got.Count, got.Breakdown, want)
	}

	// The workspace owner sees the private agent, still without any DM tuple.
	ownerValues := workingAgentsFacetValues(t, workingAgentsFacetRequest(scope, nil))
	if _, ok := ownerValues[privateID]; !ok {
		t.Errorf("workspace owner should see the private agent: %+v", ownerValues)
	}
	for _, v := range ownerValues {
		for _, entry := range v.Breakdown {
			switch entry.Model {
			case "model-dm", "model-autopilot", "model-no-issue":
				t.Errorf("excluded run leaked into the breakdown: %+v", entry)
			}
		}
	}
}

// CHE-12151. An agent the viewer may see can also run on issues in a private
// project the viewer is not a member of. Those runs must vanish from the count
// and from the breakdown together, while a project member still sees them.
func TestIssueTableWorkingAgentsFacetBreakdownExcludesPrivateProjectRuns(t *testing.T) {
	f := newPrivateProjectFixture(t)
	rt := dbfx.Runtime(t, "breakdown-private-rt", testutil.Cols{"device_info": "host-a"})
	// Workspace-visible, so every viewer may see the agent itself; only the
	// private project's runs differ between viewers.
	agentID := dbfx.Agent(t, "breakdown private-project agent", "", testutil.Cols{"permission_mode": "public_to"})
	dbfx.Insert(t, "agent_invocation_target", testutil.Cols{
		"agent_id": agentID, "target_type": "workspace", "target_id": testWorkspaceID,
	})
	dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": rt, "issue_id": f.publicIssue, "status": "running", "claimed_model": "model-visible",
	})
	dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": rt, "issue_id": f.secretIssue, "status": "running", "claimed_model": "model-secret",
	})

	scope := map[string]any{"kind": "workspace"}
	outsider := workingAgentsFacetValues(t, asUser(workingAgentsFacetRequest(scope, nil), f.outsider))[agentID]
	wantVisible := []issueTableWorkingAgentBreakdown{
		{HostName: "host-a", RuntimeName: "breakdown-private-rt", Model: "model-visible", PresetName: "default", Count: 1},
	}
	if outsider.Count != 1 || !reflect.DeepEqual(outsider.Breakdown, wantVisible) {
		t.Errorf("outsider: count = %d, breakdown = %+v; want count 1, breakdown %+v", outsider.Count, outsider.Breakdown, wantVisible)
	}

	insider := workingAgentsFacetValues(t, asUser(workingAgentsFacetRequest(scope, nil), f.insider))[agentID]
	if insider.Count != 2 || len(insider.Breakdown) != 2 {
		t.Errorf("insider: count = %d, breakdown = %+v; want both runs", insider.Count, insider.Breakdown)
	}
}
