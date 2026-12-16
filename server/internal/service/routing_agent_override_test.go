package service

import "testing"

// CHE-12670: an override of a step that is not a routing step is ignored by the
// handoff lookup as well as by Router membership.
func TestAgentForIgnoresNonRoutingStepOverrides(t *testing.T) {
	cfg := RoutingAgentConfig{AgentID: "router", Statuses: []string{"todo"}, Overrides: map[string]string{
		"in_review":    "eng",
		"wf:in_review": "eng",
		"wf:todo":      "scoped",
	}}
	for _, status := range []string{"in_review"} {
		if got := cfg.AgentFor("wf", status); got != "" {
			t.Errorf("AgentFor(wf, %s) = %q, want none: not a routing step", status, got)
		}
	}
	if got := cfg.AgentFor("wf", "todo"); got != "scoped" {
		t.Errorf("AgentFor(wf, todo) = %q, want the scoped override", got)
	}
	if got := cfg.AgentFor("other", "todo"); got != "router" {
		t.Errorf("AgentFor(other, todo) = %q, want the primary", got)
	}
	def := RoutingAgentConfig{AgentID: "router", Overrides: map[string]string{"need_decision": "eng", "in_progress": "eng"}}
	if got := def.AgentFor("", "need_decision"); got != "eng" {
		t.Errorf("default statuses: need_decision = %q, want eng", got)
	}
	if got := def.AgentFor("", "in_progress"); got != "" {
		t.Errorf("default statuses: in_progress = %q, want none", got)
	}
	if (RoutingAgentConfig{Overrides: map[string]string{"todo": "eng"}}).AgentFor("", "todo") != "" {
		t.Error("routing off must route nothing")
	}
}
