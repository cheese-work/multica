package capability

// L1Entry is one cell of the provider ceiling table (plan 3.1).
type L1Entry struct {
	// Controlled is false for providers the stamp does not control. Their
	// runs keep today's behaviour and carry no stamp field.
	Controlled bool
	// Allowed is false when the provider may never run subagents on the
	// surface; no later layer can lift it.
	Allowed bool
	// Default is the value before L2 to L4 apply.
	Default Value
}

// l1Table holds the controlled providers. Codex native multi-agent is
// allowed on issue and autopilot with default off; the runtime-cap condition
// of plan 3.1 is enforced by the CodexGuard, not here. Codex DM is not
// allowed (CHE-778: premature turn/completed).
var l1Table = map[Provider]map[Surface]L1Entry{
	ProviderClaude: {
		SurfaceIssue:     {Controlled: true, Allowed: true, Default: ValueOn},
		SurfaceAutopilot: {Controlled: true, Allowed: true, Default: ValueOn},
		SurfaceDM:        {Controlled: true, Allowed: true, Default: ValueOn},
	},
	ProviderCodex: {
		SurfaceIssue:     {Controlled: true, Allowed: true, Default: ValueOff},
		SurfaceAutopilot: {Controlled: true, Allowed: true, Default: ValueOff},
		SurfaceDM:        {Controlled: true, Allowed: false, Default: ValueOff},
	},
}

// L1 returns the provider ceiling for a provider and surface. Antigravity and
// every other provider are not controlled. A controlled provider on an
// unknown surface is not allowed: the table fails closed.
func L1(p Provider, s Surface) L1Entry {
	row, ok := l1Table[p]
	if !ok {
		return L1Entry{Controlled: false, Allowed: false, Default: ValueInherit}
	}
	if e, ok := row[s]; ok {
		return e
	}
	return L1Entry{Controlled: true, Allowed: false, Default: ValueOff}
}
