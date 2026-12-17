package capability

import "strconv"

// RefRoleDefault is the source ref of a value that came from the built-in
// role table (plan 3.3).
const RefRoleDefault = "role_default"

// CodexGuard decides whether Codex subagents may be stamped on. Step 9 of the
// plan replaces the default with the runtime-cap check under the runtime
// claim lock (plan 4.5).
type CodexGuard func(Input) bool

// DefaultCodexGuard returns false: until step 9 merges, Codex "on" is stamped
// off with source ref runtime_guard_pending (plan 4.5, item 4).
func DefaultCodexGuard(Input) bool { return false }

// Resolve returns the effective stamp for in, using DefaultCodexGuard.
func Resolve(in Input) Stamp { return ResolveWithGuard(in, DefaultCodexGuard) }

// ResolveWithGuard is Resolve with an explicit Codex guard. It is pure: the
// guard is the only outside call, and it runs only when the result would be
// Codex on.
//
// Contract (plan 3.2): a hard deny wins and stops resolution. Hard deny is L1
// not allowed, any matching L2 deny rule, or an L3 agent value "deny". There
// is no specificity and rule order never changes the value.
func ResolveWithGuard(in Input, guard CodexGuard) Stamp {
	if guard == nil {
		guard = DefaultCodexGuard
	}
	out := func(s Subagents) Stamp { return Stamp{Subagents: s, Teams: ValueOff} }

	l1 := L1(in.Provider, in.Surface)
	if !l1.Controlled {
		ref := RefInherit
		if in.Provider == ProviderAntigravity {
			ref = RefNotControllable
		}
		return out(Subagents{Value: ValueInherit, SourceLayer: LayerL1, SourceRef: ref})
	}
	if !l1.Allowed {
		return out(Subagents{Value: ValueOff, SourceLayer: LayerL1, SourceRef: RefNotAllowed, Deny: true})
	}

	// L2: collect the lowest matching deny and allow rule.
	denyAt, allowAt := -1, -1
	for i, r := range in.Rules {
		if !ruleMatches(r, in) {
			continue
		}
		switch r.Effect {
		case EffectDeny:
			if denyAt < 0 {
				denyAt = i
			}
		case EffectAllow:
			if allowAt < 0 {
				allowAt = i
			}
		}
	}
	if denyAt >= 0 {
		return out(Subagents{Value: ValueOff, SourceLayer: LayerL2, SourceRef: strconv.Itoa(denyAt),
			Deny: true, Reason: in.Rules[denyAt].Reason})
	}

	// L3 agent: a stored value wins over the role default.
	agent, agentRef := in.AgentSubagents, RefAgent
	if agent == AgentAbsent {
		agent, agentRef = RoleDefault(in.AgentSeedKey), RefRoleDefault
	}
	if agent == AgentDeny {
		return out(Subagents{Value: ValueOff, SourceLayer: LayerL3, SourceRef: RefAgentDeny, Deny: true})
	}

	value, layer, ref := l1.Default, LayerL1, RefDefault
	set := func(v Value, l Layer, r string) { value, layer, ref = v, l, r }
	if allowAt >= 0 {
		set(ValueOn, LayerL2, strconv.Itoa(allowAt))
	}
	switch agent {
	case AgentOn:
		set(ValueOn, LayerL3, agentRef)
	case AgentOff:
		set(ValueOff, LayerL3, agentRef)
	}
	switch in.PresetSubagents {
	case OverrideOn:
		set(ValueOn, LayerL3, RefPreset)
	case OverrideOff:
		set(ValueOff, LayerL3, RefPreset)
	}

	// L4: member-added labels, then the DM override. Agent-added labels are
	// ignored. A member's swarm:on and swarm:off together resolve to off.
	var labelOn, labelOff bool
	for _, l := range in.Labels {
		if !l.ByMember {
			continue
		}
		switch l.Name {
		case LabelSwarmOn:
			labelOn = true
		case LabelSwarmOff:
			labelOff = true
		}
	}
	switch {
	case labelOff:
		set(ValueOff, LayerL4, RefLabelOff)
	case labelOn:
		set(ValueOn, LayerL4, RefLabelOn)
	}
	if in.Surface == SurfaceDM {
		switch in.DMOverride {
		case OverrideOn:
			set(ValueOn, LayerL4, RefDMOverride)
		case OverrideOff:
			set(ValueOff, LayerL4, RefDMOverride)
		}
	}

	max := resolveMax(in)
	if value == ValueOn && max != nil && *max == 0 {
		return out(Subagents{Value: ValueOff, SourceLayer: LayerL3, SourceRef: RefMaxZero})
	}
	if value != ValueOn {
		return out(Subagents{Value: value, SourceLayer: layer, SourceRef: ref})
	}
	if in.Provider == ProviderCodex {
		if !guard(in) {
			return out(Subagents{Value: ValueOff, SourceLayer: LayerL1, SourceRef: RefRuntimeGuardPending})
		}
		if max == nil {
			one := 1
			max = &one
		}
	}
	return out(Subagents{Value: ValueOn, Max: max, SourceLayer: layer, SourceRef: ref})
}

func ruleMatches(r Rule, in Input) bool {
	return (r.Surface == Wildcard || r.Surface == string(in.Surface)) &&
		(r.Provider == Wildcard || r.Provider == string(in.Provider))
}

// resolveMax returns the smallest of the agent and preset max_subagents after
// defaults, clamped to 0..MaxSubagentsLimit, or nil when neither is set.
func resolveMax(in Input) *int {
	presetMax := in.PresetMax
	if presetMax == nil {
		presetMax = PresetDefaultMax(in.PresetSeedName)
	}
	var out *int
	for _, m := range []*int{in.AgentMax, presetMax} {
		if m == nil {
			continue
		}
		v := min(max(*m, 0), MaxSubagentsLimit)
		if out == nil || v < *out {
			out = &v
		}
	}
	return out
}
