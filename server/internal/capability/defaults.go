package capability

// RoleDefault returns the built-in subagents default for a G4 seed key.
func RoleDefault(seedKey string) AgentValue { return AgentAbsent }

// PresetDefaultMax returns the built-in max_subagents for a preset seed name.
func PresetDefaultMax(seedName string) *int { return nil }
