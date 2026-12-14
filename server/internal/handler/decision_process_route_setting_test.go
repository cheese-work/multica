package handler

import "testing"

// CHE-12195: the settings write refuses a routing value that cannot route.
func TestValidateProcessRouteSetting(t *testing.T) {
	const leader = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name     string
		settings any
		wantErr  bool
	}{
		{"key absent", map[string]any{"other": 1}, false},
		{"not an object body", "x", false},
		{"off", map[string]any{"decision_process_routing": map[string]any{"mode": "off"}}, false},
		{"route with a leader", map[string]any{"decision_process_routing": map[string]any{"mode": "route", "leader_agent_id": leader}}, false},
		{"warn with a leader", map[string]any{"decision_process_routing": map[string]any{"mode": "warn", "leader_agent_id": leader}}, false},
		{"route without a leader", map[string]any{"decision_process_routing": map[string]any{"mode": "route"}}, true},
		{"route with a malformed leader", map[string]any{"decision_process_routing": map[string]any{"mode": "route", "leader_agent_id": "nope"}}, true},
		{"unknown mode", map[string]any{"decision_process_routing": map[string]any{"mode": "block", "leader_agent_id": leader}}, true},
		{"not an object", map[string]any{"decision_process_routing": "route"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateProcessRouteSetting(tc.settings); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
