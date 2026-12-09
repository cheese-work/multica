package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisionaction"
)

const routingSeed = `{"compact_prompt":"old","background_agents":{"other":{"k":1},"routing":{"agent_id":"00000000-0000-4000-8000-000000000001","dm_title":"t","overrides":{"todo":"00000000-0000-4000-8000-000000000002"},"statuses":["todo","blocked"]}}}`

func routingStatusesParams(test *testing.T, statuses []string, edit func(map[string]any)) map[string]any {
	test.Helper()
	raw, _ := json.Marshal(statuses)
	params := map[string]any{
		"workspace_id": testWorkspaceID, "settings": map[string]any{decisionaction.RoutingStatusesKey: statuses},
		"base_sha256":  liveSettingsDigest(test, decisionaction.RoutingStatusesKey),
		"after_sha256": patchDigest(test, map[string]any{decisionaction.RoutingStatusesKey: json.RawMessage(raw)}),
	}
	if edit != nil {
		edit(params)
	}
	return params
}

func TestSettingsPatchRoutingStatusesWritesOnlyThatField(test *testing.T) {
	setWorkspaceSettings(test, routingSeed)
	// liveSettingsDigest reads flat keys, so build the base from the nested value.
	base, _ := decisionaction.SettingsDigest(testWorkspaceID, map[string]json.RawMessage{decisionaction.RoutingStatusesKey: json.RawMessage(`["todo","blocked"]`)})
	params := routingStatusesParams(test, []string{"in_review", "in_progress"}, func(p map[string]any) { p["base_sha256"] = base })
	request, _ := fileSettings(test, http.StatusCreated, params)
	request.approveOwner(test, withVerifier(acceptingVerifier), http.StatusOK)

	var bg map[string]json.RawMessage
	_ = json.Unmarshal(storedSettings(test)["background_agents"], &bg)
	var routing map[string]json.RawMessage
	_ = json.Unmarshal(bg["routing"], &routing)
	if string(routing["statuses"]) != `["in_review", "in_progress"]` && string(routing["statuses"]) != `["in_review","in_progress"]` {
		test.Fatalf("statuses = %s", routing["statuses"])
	}
	if string(routing["agent_id"]) != `"00000000-0000-4000-8000-000000000001"` || string(routing["dm_title"]) != `"t"` || len(routing["overrides"]) == 0 || len(bg["other"]) == 0 {
		test.Fatalf("siblings changed: %s", storedSettings(test)["background_agents"])
	}
	if string(storedSettings(test)["compact_prompt"]) != `"old"` {
		test.Fatalf("unnamed key changed")
	}
}

func TestSettingsPatchRoutingStatusesRefusals(test *testing.T) {
	for _, tc := range []struct {
		name     string
		seed     string
		statuses []string
		want     int
	}{
		{"unknown status key", routingSeed, []string{"todo", "not_a_status"}, http.StatusBadRequest},
		{"empty array", routingSeed, []string{}, http.StatusBadRequest},
		{"no routing job", `{"compact_prompt":"old"}`, []string{"todo"}, http.StatusBadRequest},
	} {
		test.Run(tc.name, func(test *testing.T) {
			setWorkspaceSettings(test, tc.seed)
			fileSettings(test, tc.want, routingStatusesParams(test, tc.statuses, nil))
		})
	}
}

func TestSettingsPatchRoutingSiblingFieldsStayDenylisted(test *testing.T) {
	setWorkspaceSettings(test, routingSeed)
	for _, key := range []string{"background_agents", "background_agents.routing", "background_agents.routing.agent_id", "background_agents.routing.overrides"} {
		fileSettings(test, http.StatusForbidden, map[string]any{
			"workspace_id": testWorkspaceID, "settings": map[string]any{key: "x"},
			"base_sha256": liveSettingsDigest(test, key), "after_sha256": patchDigest(test, map[string]any{key: "x"}),
		})
	}
}
