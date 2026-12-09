package decisionaction

import (
	"encoding/json"
	"testing"
)

func TestNormalizeRoutingStatuses(t *testing.T) {
	got, err := NormalizeRoutingStatuses(json.RawMessage(`[" Approved","todo","approved"]`))
	if err != nil || string(got) != `["approved","todo"]` {
		t.Fatalf("got %s, %v", got, err)
	}
	for _, bad := range []string{`[]`, `["",""]`, `"todo"`, `[1]`, `["a:b"]`, `null`} {
		if _, err := NormalizeRoutingStatuses(json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestRoutingStatusesIsOnTheAllowTableAndSiblingsAreNot(t *testing.T) {
	if err := CheckConfigChange(SettingsField, []string{RoutingStatusesKey}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"background_agents", "background_agents.routing", "background_agents.routing.agent_id", "background_agents.routing.overrides", "background_agents.routing.dm_title"} {
		if err := CheckConfigChange(SettingsField, []string{key}); err == nil {
			t.Errorf("%s accepted", key)
		}
	}
}

func TestSetSettingValueTouchesOnlyStatuses(t *testing.T) {
	stored := map[string]json.RawMessage{
		"background_agents": json.RawMessage(`{"other":{"k":1},"routing":{"agent_id":"a","dm_title":"t","overrides":{"todo":"b"},"statuses":["todo"]}}`),
		"unrelated":         json.RawMessage(`1`),
	}
	if got := string(SettingValue(stored, RoutingStatusesKey)); got != `["todo"]` {
		t.Fatalf("read %s", got)
	}
	if err := SetSettingValue(stored, RoutingStatusesKey, json.RawMessage(`["approved"]`)); err != nil {
		t.Fatal(err)
	}
	var bg map[string]json.RawMessage
	_ = json.Unmarshal(stored["background_agents"], &bg)
	var routing map[string]json.RawMessage
	_ = json.Unmarshal(bg["routing"], &routing)
	if string(routing["statuses"]) != `["approved"]` || string(routing["agent_id"]) != `"a"` || string(routing["dm_title"]) != `"t"` || string(routing["overrides"]) != `{"todo":"b"}` || string(bg["other"]) != `{"k":1}` || string(stored["unrelated"]) != `1` {
		t.Fatalf("stored = %s", stored["background_agents"])
	}
	if err := SetSettingValue(stored, RoutingStatusesKey, nil); err != nil {
		t.Fatal(err)
	}
	if v := SettingValue(stored, RoutingStatusesKey); v != nil {
		t.Fatalf("not removed: %s", v)
	}
	if err := SetSettingValue(map[string]json.RawMessage{}, RoutingStatusesKey, json.RawMessage(`["todo"]`)); err == nil {
		t.Fatal("wrote without a routing job")
	}
}
