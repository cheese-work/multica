package capability

// roleDefaults is keyed by G4 seed_key, never by agent name (plan 3.3). An
// agent without a seed_key gets no role default.
var roleDefaults = map[string]AgentValue{
	"role:engineer": AgentInherit,
	"role:leader":   AgentInherit,
	"role:reviewer": AgentOff,
	"role:po":       AgentOff,
	"role:router":   AgentOff,
	"role:ops":      AgentOff,
}

// presetDefaultMax is keyed by the G4 preset seed name.
var presetDefaultMax = map[string]int{
	"quick": 0,
	"deep":  4,
}

// RoleDefault returns the built-in subagents default for a G4 seed key, or
// AgentAbsent when there is none. Resolve applies it only when the agent has
// no stored value.
func RoleDefault(seedKey string) AgentValue { return roleDefaults[seedKey] }

// PresetDefaultMax returns the built-in max_subagents for a preset seed name,
// or nil when there is none. The result is a copy. Resolve applies it only
// when the preset has no stored max_subagents.
func PresetDefaultMax(seedName string) *int {
	n, ok := presetDefaultMax[seedName]
	if !ok {
		return nil
	}
	return &n
}
