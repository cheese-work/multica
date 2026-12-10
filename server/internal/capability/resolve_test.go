package capability

import (
	"math/rand"
	"reflect"
	"testing"
)

func ip(n int) *int { return &n }

func deny(surface, provider, reason string) Rule {
	return Rule{Surface: surface, Provider: provider, Effect: EffectDeny, Reason: reason}
}

func allow(surface, provider string) Rule {
	return Rule{Surface: surface, Provider: provider, Effect: EffectAllow}
}

func claudeIssue() Input { return Input{Provider: ProviderClaude, Surface: SurfaceIssue} }

func assertValue(t *testing.T, got Stamp, want Value) {
	t.Helper()
	if got.Subagents.Value != want {
		t.Fatalf("value = %q (layer %s ref %q), want %q", got.Subagents.Value, got.Subagents.SourceLayer, got.Subagents.SourceRef, want)
	}
}

func TestResolveL1Defaults(t *testing.T) {
	cases := []struct {
		p    Provider
		s    Surface
		want Value
	}{
		{ProviderClaude, SurfaceIssue, ValueOn},
		{ProviderClaude, SurfaceAutopilot, ValueOn},
		{ProviderClaude, SurfaceDM, ValueOn},
		{ProviderCodex, SurfaceIssue, ValueOff},
		{ProviderCodex, SurfaceAutopilot, ValueOff},
		{ProviderAntigravity, SurfaceIssue, ValueInherit},
		{"hermes", SurfaceDM, ValueInherit},
	}
	for _, c := range cases {
		got := Resolve(Input{Provider: c.p, Surface: c.s})
		assertValue(t, got, c.want)
		if got.Subagents.SourceLayer != LayerL1 {
			t.Errorf("%s/%s layer = %s, want L1", c.p, c.s, got.Subagents.SourceLayer)
		}
		if got.Subagents.Deny {
			t.Errorf("%s/%s default must not be a deny", c.p, c.s)
		}
	}
}

func TestResolveL1CodexDMNotAllowed(t *testing.T) {
	got := Resolve(Input{Provider: ProviderCodex, Surface: SurfaceDM})
	assertValue(t, got, ValueOff)
	s := got.Subagents
	if !s.Deny || s.SourceLayer != LayerL1 || s.SourceRef != RefNotAllowed {
		t.Fatalf("got %+v, want L1 deny %s", s, RefNotAllowed)
	}
}

func TestResolveWildcardDenyExactAllowIsOff(t *testing.T) {
	in := claudeIssue()
	in.Rules = []Rule{deny(Wildcard, "claude", "r"), allow("issue", "claude")}
	got := Resolve(in)
	assertValue(t, got, ValueOff)
	if !got.Subagents.Deny || got.Subagents.SourceLayer != LayerL2 || got.Subagents.SourceRef != "0" {
		t.Fatalf("got %+v", got.Subagents)
	}
}

func TestResolveExactDenyWildcardAllowIsOff(t *testing.T) {
	in := claudeIssue()
	in.Rules = []Rule{allow(Wildcard, Wildcard), deny("issue", "claude", "r")}
	got := Resolve(in)
	assertValue(t, got, ValueOff)
	if got.Subagents.SourceRef != "1" {
		t.Fatalf("source_ref = %q, want 1", got.Subagents.SourceRef)
	}
}

func TestResolveTwoDeniesLowerSourceRef(t *testing.T) {
	in := claudeIssue()
	in.Rules = []Rule{allow("dm", "claude"), deny("issue", Wildcard, "first"), deny(Wildcard, "claude", "second")}
	got := Resolve(in)
	assertValue(t, got, ValueOff)
	if got.Subagents.SourceRef != "1" || got.Subagents.Reason != "first" {
		t.Fatalf("got ref %q reason %q, want 1 / first", got.Subagents.SourceRef, got.Subagents.Reason)
	}
}

func TestResolveNonMatchingRulesIgnored(t *testing.T) {
	in := claudeIssue()
	in.Rules = []Rule{deny("dm", "claude", ""), deny("issue", "codex", "")}
	assertValue(t, Resolve(in), ValueOn)
}

func TestResolveRuleOrderDoesNotMatter(t *testing.T) {
	rules := []Rule{
		deny("dm", Wildcard, "a"), allow(Wildcard, "claude"), deny("issue", "claude", "b"),
		allow("issue", Wildcard), deny(Wildcard, "codex", "c"), allow("autopilot", "claude"),
	}
	inputs := []struct {
		in Input
		v  Value
	}{
		{Input{Provider: ProviderClaude, Surface: SurfaceIssue}, ValueOff},                         // deny issue/claude
		{Input{Provider: ProviderClaude, Surface: SurfaceDM}, ValueOff},                            // deny dm/*
		{Input{Provider: ProviderClaude, Surface: SurfaceAutopilot}, ValueOn},                      // allow only
		{Input{Provider: ProviderCodex, Surface: SurfaceIssue, AgentSubagents: AgentOn}, ValueOff}, // deny */codex
		{Input{Provider: ProviderCodex, Surface: SurfaceAutopilot}, ValueOff},                      // deny */codex
	}
	rng := rand.New(rand.NewSource(1))
	for _, c := range inputs {
		base := c.in
		base.Rules = rules
		want := ResolveWithGuard(base, func(Input) bool { return true })
		assertValue(t, want, c.v)
		for i := 0; i < 200; i++ {
			shuffled := append([]Rule(nil), rules...)
			rng.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
			in := base
			in.Rules = shuffled
			got := ResolveWithGuard(in, func(Input) bool { return true })
			// source_ref is a rule index, so it follows the stored order by
			// contract; every other field must not.
			got.Subagents.SourceRef, want.Subagents.SourceRef = "", ""
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s/%s order %v: got %+v, want %+v", base.Provider, base.Surface, shuffled, got, want)
			}
			want = ResolveWithGuard(base, func(Input) bool { return true })
		}
	}
}

func TestResolveDuplicateAllowsOn(t *testing.T) {
	in := Input{Provider: ProviderCodex, Surface: SurfaceIssue, Rules: []Rule{allow("issue", "codex"), allow(Wildcard, "codex")}}
	got := ResolveWithGuard(in, func(Input) bool { return true })
	assertValue(t, got, ValueOn)
	if got.Subagents.SourceLayer != LayerL2 || got.Subagents.SourceRef != "0" {
		t.Fatalf("got %+v, want L2 ref 0", got.Subagents)
	}
}

func TestResolveSwarmOnCannotTurnOnCodexDM(t *testing.T) {
	in := Input{Provider: ProviderCodex, Surface: SurfaceDM, DMOverride: OverrideOn, AgentSubagents: AgentOn,
		Rules: []Rule{allow(Wildcard, Wildcard)}}
	got := ResolveWithGuard(in, func(Input) bool { return true })
	assertValue(t, got, ValueOff)
	if got.Subagents.SourceLayer != LayerL1 || !got.Subagents.Deny {
		t.Fatalf("got %+v, want L1 deny", got.Subagents)
	}
}

func TestResolveSwarmLabelCannotPassL2Deny(t *testing.T) {
	in := claudeIssue()
	in.Rules = []Rule{deny("issue", "claude", "no")}
	in.Labels = []Label{{Name: LabelSwarmOn, ByMember: true}}
	got := Resolve(in)
	assertValue(t, got, ValueOff)
	if got.Subagents.SourceLayer != LayerL2 {
		t.Fatalf("layer = %s, want L2", got.Subagents.SourceLayer)
	}
	in.Provider, in.Surface, in.Rules, in.DMOverride, in.Labels = ProviderClaude, SurfaceDM, []Rule{deny("dm", "*", "")}, OverrideOn, nil
	assertValue(t, Resolve(in), ValueOff)
}

func TestResolveL3DenyBeatsSwarmOn(t *testing.T) {
	in := Input{Provider: ProviderClaude, Surface: SurfaceDM, AgentSubagents: AgentDeny, DMOverride: OverrideOn,
		Labels: []Label{{Name: LabelSwarmOn, ByMember: true}}}
	got := Resolve(in)
	assertValue(t, got, ValueOff)
	if got.Subagents.SourceLayer != LayerL3 || !got.Subagents.Deny || got.Subagents.SourceRef != RefAgentDeny {
		t.Fatalf("got %+v", got.Subagents)
	}
}

func TestResolveAgentAddedLabelIgnored(t *testing.T) {
	in := Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSubagents: AgentOff,
		Labels: []Label{{Name: LabelSwarmOn, ByMember: false}}}
	assertValue(t, Resolve(in), ValueOff)
	in = Input{Provider: ProviderClaude, Surface: SurfaceIssue, Labels: []Label{{Name: LabelSwarmOff, ByMember: false}}}
	assertValue(t, Resolve(in), ValueOn)
}

func TestResolveMemberLabelAndDMOverrideApply(t *testing.T) {
	in := Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSubagents: AgentOff,
		Labels: []Label{{Name: LabelSwarmOn, ByMember: true}}}
	got := Resolve(in)
	assertValue(t, got, ValueOn)
	if got.Subagents.SourceLayer != LayerL4 || got.Subagents.SourceRef != RefLabelOn {
		t.Fatalf("got %+v", got.Subagents)
	}
	in = Input{Provider: ProviderClaude, Surface: SurfaceDM, DMOverride: OverrideOff}
	got = Resolve(in)
	assertValue(t, got, ValueOff)
	if got.Subagents.Deny || got.Subagents.SourceLayer != LayerL4 || got.Subagents.SourceRef != RefDMOverride {
		t.Fatalf("got %+v", got.Subagents)
	}
	// /swarm applies to the DM surface only.
	in = Input{Provider: ProviderClaude, Surface: SurfaceIssue, DMOverride: OverrideOff}
	assertValue(t, Resolve(in), ValueOn)
}

func TestResolveConflictingLabelsOffWins(t *testing.T) {
	in := claudeIssue()
	in.Labels = []Label{{Name: LabelSwarmOn, ByMember: true}, {Name: LabelSwarmOff, ByMember: true}}
	assertValue(t, Resolve(in), ValueOff)
}

func TestResolveL3PrecedenceAndInherit(t *testing.T) {
	// agent on over L1 default off (codex issue), preset off over agent on.
	g := func(Input) bool { return true }
	in := Input{Provider: ProviderCodex, Surface: SurfaceIssue, AgentSubagents: AgentOn}
	assertValue(t, ResolveWithGuard(in, g), ValueOn)
	in.PresetSubagents = OverrideOff
	assertValue(t, ResolveWithGuard(in, g), ValueOff)
	// inherit leaves the lower value alone.
	in = Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSubagents: AgentInherit}
	assertValue(t, Resolve(in), ValueOn)
	// L4 beats L3.
	in = Input{Provider: ProviderClaude, Surface: SurfaceDM, PresetSubagents: OverrideOff, DMOverride: OverrideOn}
	assertValue(t, Resolve(in), ValueOn)
}

func TestResolveMaxSubagentsZeroBeatsSwarmOn(t *testing.T) {
	in := Input{Provider: ProviderClaude, Surface: SurfaceDM, DMOverride: OverrideOn, PresetMax: ip(0)}
	got := Resolve(in)
	assertValue(t, got, ValueOff)
	if got.Subagents.SourceLayer != LayerL3 || got.Subagents.SourceRef != RefMaxZero || got.Subagents.Max != nil {
		t.Fatalf("got %+v", got.Subagents)
	}
	in = Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentMax: ip(0), PresetMax: ip(4)}
	assertValue(t, Resolve(in), ValueOff)
}

func TestResolveMaxIsSmallestAndClamped(t *testing.T) {
	in := Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentMax: ip(6), PresetMax: ip(3)}
	got := Resolve(in)
	if got.Subagents.Max == nil || *got.Subagents.Max != 3 {
		t.Fatalf("max = %v, want 3", got.Subagents.Max)
	}
	in = Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentMax: ip(99)}
	if got := Resolve(in); got.Subagents.Max == nil || *got.Subagents.Max != MaxSubagentsLimit {
		t.Fatalf("max = %v, want %d", got.Subagents.Max, MaxSubagentsLimit)
	}
	// no stored max on Claude: no ceiling.
	if got := Resolve(claudeIssue()); got.Subagents.Max != nil {
		t.Fatalf("max = %v, want nil", got.Subagents.Max)
	}
	// off carries no max.
	in = Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSubagents: AgentOff, AgentMax: ip(4)}
	if got := Resolve(in); got.Subagents.Max != nil {
		t.Fatalf("off max = %v, want nil", got.Subagents.Max)
	}
}

func TestResolveCodexOnWithoutMaxIsOne(t *testing.T) {
	in := Input{Provider: ProviderCodex, Surface: SurfaceIssue, AgentSubagents: AgentOn}
	got := ResolveWithGuard(in, func(Input) bool { return true })
	assertValue(t, got, ValueOn)
	if got.Subagents.Max == nil || *got.Subagents.Max != 1 {
		t.Fatalf("max = %v, want 1", got.Subagents.Max)
	}
	in.AgentMax = ip(4)
	got = ResolveWithGuard(in, func(Input) bool { return true })
	if got.Subagents.Max == nil || *got.Subagents.Max != 4 {
		t.Fatalf("max = %v, want 4", got.Subagents.Max)
	}
}

func TestResolveCodexOnGuardPending(t *testing.T) {
	in := Input{Provider: ProviderCodex, Surface: SurfaceIssue, AgentSubagents: AgentOn}
	for name, got := range map[string]Stamp{
		"Resolve":           Resolve(in),
		"DefaultCodexGuard": ResolveWithGuard(in, DefaultCodexGuard),
		"guard false":       ResolveWithGuard(in, func(Input) bool { return false }),
	} {
		assertValue(t, got, ValueOff)
		s := got.Subagents
		if s.SourceLayer != LayerL1 || s.SourceRef != RefRuntimeGuardPending || s.Max != nil || s.Deny {
			t.Errorf("%s: got %+v", name, s)
		}
	}
	// the guard is not asked when Codex is not on.
	called := false
	ResolveWithGuard(Input{Provider: ProviderCodex, Surface: SurfaceIssue}, func(Input) bool { called = true; return true })
	if called {
		t.Error("guard called although Codex was not on")
	}
	// nor for Claude.
	ResolveWithGuard(claudeIssue(), func(Input) bool { called = true; return false })
	if called {
		t.Error("guard called for claude")
	}
	if !DefaultCodexGuard(in) == false {
		t.Error("DefaultCodexGuard must return false")
	}
}

func TestResolveUncontrolledProvidersInherit(t *testing.T) {
	in := Input{Provider: ProviderAntigravity, Surface: SurfaceIssue, AgentSubagents: AgentOn, DMOverride: OverrideOn,
		Rules: []Rule{deny(Wildcard, Wildcard, "")}}
	got := Resolve(in)
	assertValue(t, got, ValueInherit)
	if got.Subagents.SourceRef != RefNotControllable || got.Subagents.Deny || got.Subagents.Max != nil {
		t.Fatalf("antigravity: %+v", got.Subagents)
	}
	got = Resolve(Input{Provider: "hermes", Surface: SurfaceIssue, AgentSubagents: AgentDeny})
	assertValue(t, got, ValueInherit)
	if got.Subagents.SourceRef != RefInherit {
		t.Fatalf("hermes: %+v", got.Subagents)
	}
}

func TestResolveTeamsAlwaysOff(t *testing.T) {
	providers := []Provider{ProviderClaude, ProviderCodex, ProviderAntigravity, "hermes", ""}
	surfaces := []Surface{SurfaceIssue, SurfaceAutopilot, SurfaceDM, ""}
	agents := []AgentValue{AgentAbsent, AgentInherit, AgentOn, AgentOff, AgentDeny}
	overrides := []Override{OverrideNone, OverrideOn, OverrideOff}
	ruleSets := [][]Rule{nil, {allow(Wildcard, Wildcard)}, {deny(Wildcard, Wildcard, "")}}
	for _, p := range providers {
		for _, s := range surfaces {
			for _, a := range agents {
				for _, o := range overrides {
					for _, rs := range ruleSets {
						in := Input{Provider: p, Surface: s, AgentSubagents: a, PresetSubagents: o, DMOverride: o, Rules: rs,
							Labels: []Label{{Name: LabelSwarmOn, ByMember: true}}}
						for _, g := range []CodexGuard{DefaultCodexGuard, func(Input) bool { return true }} {
							if got := ResolveWithGuard(in, g); got.Teams != ValueOff {
								t.Fatalf("teams = %q for %+v", got.Teams, in)
							}
						}
					}
				}
			}
		}
	}
}

func TestResolveRoleAndPresetDefaultsOnlyWhenAbsent(t *testing.T) {
	// reviewer role default off, applied when the stored value is absent.
	in := Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSeedKey: "role:reviewer"}
	got := Resolve(in)
	assertValue(t, got, ValueOff)
	if got.Subagents.SourceLayer != LayerL3 || got.Subagents.Deny {
		t.Fatalf("got %+v", got.Subagents)
	}
	// stored on wins over the role default.
	in.AgentSubagents = AgentOn
	assertValue(t, Resolve(in), ValueOn)
	// engineer inherits: Claude stays on.
	assertValue(t, Resolve(Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSeedKey: "role:engineer"}), ValueOn)
	// a role default is not a deny: swarm:on from a member may lift it.
	in = Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSeedKey: "role:ops",
		Labels: []Label{{Name: LabelSwarmOn, ByMember: true}}}
	assertValue(t, Resolve(in), ValueOn)
	// preset quick: max 0 → off; stored max wins over the default.
	assertValue(t, Resolve(Input{Provider: ProviderClaude, Surface: SurfaceIssue, PresetSeedName: "quick"}), ValueOff)
	got = Resolve(Input{Provider: ProviderClaude, Surface: SurfaceIssue, PresetSeedName: "quick", PresetMax: ip(2)})
	assertValue(t, got, ValueOn)
	if got.Subagents.Max == nil || *got.Subagents.Max != 2 {
		t.Fatalf("max = %v, want 2", got.Subagents.Max)
	}
	got = Resolve(Input{Provider: ProviderClaude, Surface: SurfaceIssue, PresetSeedName: "deep"})
	if got.Subagents.Max == nil || *got.Subagents.Max != 4 {
		t.Fatalf("deep max = %v, want 4", got.Subagents.Max)
	}
	got = Resolve(Input{Provider: ProviderClaude, Surface: SurfaceIssue, PresetSeedName: "deep", PresetMax: ip(2)})
	if got.Subagents.Max == nil || *got.Subagents.Max != 2 {
		t.Fatalf("deep stored max = %v, want 2", got.Subagents.Max)
	}
	// unknown seed names and keys: no default.
	assertValue(t, Resolve(Input{Provider: ProviderClaude, Surface: SurfaceIssue, AgentSeedKey: "x", PresetSeedName: "y"}), ValueOn)
}
