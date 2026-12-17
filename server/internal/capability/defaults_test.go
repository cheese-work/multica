package capability

import "testing"

func TestRoleDefaults(t *testing.T) {
	want := map[string]AgentValue{
		"role:engineer": AgentInherit,
		"role:leader":   AgentInherit,
		"role:reviewer": AgentOff,
		"role:po":       AgentOff,
		"role:router":   AgentOff,
		"role:ops":      AgentOff,
		"":              AgentAbsent,
		"role:unknown":  AgentAbsent,
		"Engineer":      AgentAbsent, // keyed by seed_key, never by name
	}
	for k, v := range want {
		if got := RoleDefault(k); got != v {
			t.Errorf("RoleDefault(%q) = %q, want %q", k, got, v)
		}
	}
}

func TestPresetDefaults(t *testing.T) {
	if got := PresetDefaultMax("quick"); got == nil || *got != 0 {
		t.Errorf("quick = %v, want 0", got)
	}
	if got := PresetDefaultMax("deep"); got == nil || *got != 4 {
		t.Errorf("deep = %v, want 4", got)
	}
	for _, n := range []string{"", "standard", "Deep"} {
		if got := PresetDefaultMax(n); got != nil {
			t.Errorf("PresetDefaultMax(%q) = %d, want nil", n, *got)
		}
	}
	// callers must not be able to mutate the table.
	if p := PresetDefaultMax("deep"); p != nil {
		*p = 9
	}
	if got := PresetDefaultMax("deep"); got == nil || *got != 4 {
		t.Errorf("table mutated or missing: %v", got)
	}
}
