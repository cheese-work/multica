package handler

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisionaction"
)

const routingStored = `{"dm_title":{"agent_id":"a1"},"routing":{"agent_id":"r1","fallback_agent_id":"r2","statuses":["todo","blocked","merged","need_decision"],"overrides":{"todo":"r3"}}}`

func patchBackgroundAgents(t *testing.T, stored, patch string) (map[string]json.RawMessage, error) {
	t.Helper()
	storedSettings := map[string]json.RawMessage{}
	if stored != "" {
		storedSettings["background_agents"] = json.RawMessage(stored)
	}
	return settingsPatchAfter(storedSettings, map[string]json.RawMessage{"background_agents": json.RawMessage(patch)})
}

func TestBackgroundAgentsIsOnTheSettingsAllowTable(t *testing.T) {
	if err := decisionaction.CheckConfigChange(decisionaction.SettingsField, []string{"background_agents"}); err != nil {
		t.Fatalf("background_agents is not on the workspace.settings allow table: %v", err)
	}
}

func TestRoutingStatusesPatchChangesOnlyStatuses(t *testing.T) {
	after, err := patchBackgroundAgents(t, routingStored, `{"routing":{"statuses":["todo","merged"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal(after["background_agents"], &got); err != nil {
		t.Fatal(err)
	}
	routing := got["routing"]
	if statuses, _ := json.Marshal(routing["statuses"]); string(statuses) != `["todo","merged"]` {
		t.Fatalf("statuses = %s", statuses)
	}
	if routing["agent_id"] != "r1" || routing["fallback_agent_id"] != "r2" || routing["overrides"].(map[string]any)["todo"] != "r3" {
		t.Fatalf("a field the patch did not name changed: %v", routing)
	}
	if got["dm_title"]["agent_id"] != "a1" {
		t.Fatalf("another job changed: %v", got)
	}
}

func TestRoutingStatusesPatchRefusesAnythingElse(t *testing.T) {
	for name, patch := range map[string]string{
		"null removes the key":      `null`,
		"agent slot":                `{"routing":{"agent_id":"x"}}`,
		"agent slot with statuses":  `{"routing":{"agent_id":"x","statuses":["todo"]}}`,
		"overrides":                 `{"routing":{"overrides":{"todo":"x"}}}`,
		"another job":               `{"dm_title":{"agent_id":"x"}}`,
		"routing and another job":   `{"routing":{"statuses":["todo"]},"dm_title":{"agent_id":"x"}}`,
		"empty list reads defaults": `{"routing":{"statuses":[]}}`,
		"not strings":               `{"routing":{"statuses":[1]}}`,
		"bad key":                   `{"routing":{"statuses":["Blocked "]}}`,
		"repeated":                  `{"routing":{"statuses":["todo","todo"]}}`,
		"not an object":             `["todo"]`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := patchBackgroundAgents(t, routingStored, patch); err == nil {
				t.Fatalf("patch %s was accepted", patch)
			}
		})
	}
}

// Status keys have the shape issue_status.key allows: 1 to 32 characters of
// lowercase letters, digits and underscore, starting with a letter or digit.
func TestRoutingStatusesAcceptsEveryStatusKeyShape(t *testing.T) {
	for name, key := range map[string]string{
		"leading digit": "2nd_review",
		"32 characters": strings.Repeat("a", 32),
		"one character": "x",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := patchBackgroundAgents(t, routingStored, `{"routing":{"statuses":["`+key+`"]}}`); err != nil {
				t.Fatalf("%q refused: %v", key, err)
			}
		})
	}
	for name, key := range map[string]string{
		"33 characters": strings.Repeat("a", 33),
		"leading _":     "_review",
		"upper case":    "Review",
		"hyphen":        "in-review",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := patchBackgroundAgents(t, routingStored, `{"routing":{"statuses":["`+key+`"]}}`); err == nil {
				t.Fatalf("%q accepted", key)
			}
		})
	}
}

func TestRoutingStatusesPatchNeedsAConfiguredRoutingAgent(t *testing.T) {
	for name, stored := range map[string]string{
		"nothing stored":   ``,
		"no routing job":   `{"dm_title":{"agent_id":"a1"}}`,
		"routing no agent": `{"routing":{"statuses":["todo"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := patchBackgroundAgents(t, stored, `{"routing":{"statuses":["todo"]}}`)
			if err == nil || !strings.Contains(err.Error(), "routing agent") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestRoutingStatusesWithoutBlockedRouteNothingForIt(t *testing.T) {
	after, err := patchBackgroundAgents(t, routingStored, `{"routing":{"statuses":["todo","merged"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	cfg := routingAgentFromSettings(map[string]any{"background_agents": mustJSONMap(t, after["background_agents"])})
	for _, status := range []string{"blocked", "need_decision"} {
		if agent := cfg.AgentFor("", status); agent != "" {
			t.Fatalf("%s still wakes the routing agent %s", status, agent)
		}
	}
	if cfg.AgentFor("", "merged") != "r1" {
		t.Fatal("merged lost its routing agent")
	}
}

func mustJSONMap(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSettingsAllowKeyMovedIgnoresBackgroundAgents(t *testing.T) {
	stored := map[string]any{"background_agents": map[string]any{"routing": map[string]any{"agent_id": "r1"}}}
	if settingsAllowKeyMoved(stored, map[string]any{}) {
		t.Fatal("background_agents has its own human-only rule and must not be reported as a moved allow-table key")
	}
}
