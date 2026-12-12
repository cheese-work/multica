package agentpreset

import (
	"reflect"
	"testing"
)

// deepPreset has three ordered targets across two providers.
func deepPreset() WorkspacePreset {
	return WorkspacePreset{
		Name: "deep",
		Targets: []Target{
			{Provider: "claude", Model: "claude-opus-5-5", ThinkingLevel: "high", ContextArgs: []string{"--autocompact", "300k"}},
			{Provider: "claude", Model: "claude-sonnet-5-5", ThinkingLevel: "low"},
			{Provider: "codex", Model: "gpt-5.5", ThinkingLevel: "high", ServiceTier: "fast"},
		},
	}
}

// Step 5: the settings of a run come from the target the claim chose.
func TestResolverUsesTargetIndex(t *testing.T) {
	in := func(provider string, index int) Input {
		return Input{
			Agent:            Agent{Provider: provider, Model: "claude-opus-5-5", ThinkingLevel: "medium"},
			WorkspacePresets: []WorkspacePreset{deepPreset()},
			DM:               sp("deep"),
			TargetIndex:      index,
		}
	}

	t.Run("index 0 is the first target", func(t *testing.T) {
		r := Resolve(in("claude", 0))
		if r.Name != "deep" || r.Source != SourceDM || r.Workspace == nil || r.TargetIndex != 0 {
			t.Fatalf("result = %+v", r)
		}
		want := Settings{Model: "claude-opus-5-5", ThinkingLevel: "high", ContextArgs: []string{"--autocompact", "300k"}}
		if !reflect.DeepEqual(r.Settings, want) {
			t.Fatalf("settings = %+v, want %+v", r.Settings, want)
		}
	})

	t.Run("index 1 changes the model and thinking level", func(t *testing.T) {
		r := Resolve(in("claude", 1))
		want := Settings{Model: "claude-sonnet-5-5", ThinkingLevel: "low"}
		if r.Name != "deep" || r.TargetIndex != 1 || !reflect.DeepEqual(r.Settings, want) {
			t.Fatalf("result = %+v, want settings %+v", r, want)
		}
	})

	t.Run("a target of another provider is skipped to base", func(t *testing.T) {
		r := Resolve(in("claude", 2))
		if r.Name != BaseName || r.Workspace != nil || len(r.Skips) != 1 || r.Skips[0].Reason != ReasonProvider {
			t.Fatalf("result = %+v, want base with a provider skip", r)
		}
	})

	t.Run("the codex target applies on a codex runtime", func(t *testing.T) {
		a := in("codex", 2)
		a.Agent.Model = "gpt-5.5"
		r := Resolve(a)
		want := Settings{Model: "gpt-5.5", ThinkingLevel: "high", ServiceTier: "fast"}
		if r.Name != "deep" || r.TargetIndex != 2 || !reflect.DeepEqual(r.Settings, want) {
			t.Fatalf("result = %+v, want settings %+v", r, want)
		}
	})

	t.Run("an index past the list is skipped to base", func(t *testing.T) {
		for _, idx := range []int{3, -1} {
			r := Resolve(in("claude", idx))
			if r.Name != BaseName || len(r.Skips) != 1 || r.Skips[0].Reason != ReasonTargetIndex {
				t.Fatalf("index %d: result = %+v, want base with a target_index skip", idx, r)
			}
		}
	})

	t.Run("an empty target field inherits the agent row", func(t *testing.T) {
		a := in("claude", 0)
		a.WorkspacePresets = []WorkspacePreset{{Name: "deep", Targets: []Target{{Provider: "claude", ThinkingLevel: "low"}}}}
		r := Resolve(a)
		want := Settings{Model: "claude-opus-5-5", ThinkingLevel: "low"}
		if !reflect.DeepEqual(r.Settings, want) {
			t.Fatalf("settings = %+v, want %+v", r.Settings, want)
		}
	})

	t.Run("the lab lock still applies to a target", func(t *testing.T) {
		a := in("claude", 1)
		a.Labs = Labs{"claude/claude-opus-5-5": "anthropic", "claude/claude-sonnet-5-5": "other"}
		r := Resolve(a)
		if r.Name != BaseName || len(r.Skips) != 1 || r.Skips[0].Reason != ReasonLab {
			t.Fatalf("result = %+v, want base with a lab skip", r)
		}
	})
}

// Step 5: a same-name agent preset wins over the workspace preset, for this agent only.
func TestAgentPresetWinsOverWorkspacePreset(t *testing.T) {
	agentDeep := Preset{Name: "deep", ThinkingLevel: sp("low")}
	base := Input{
		Agent:            Agent{Provider: "claude", Model: "claude-opus-5-5", ThinkingLevel: "medium"},
		WorkspacePresets: []WorkspacePreset{deepPreset()},
		DM:               sp("deep"),
	}

	t.Run("agent preset of the same name wins", func(t *testing.T) {
		in := base
		in.Presets = []Preset{agentDeep}
		r := Resolve(in)
		if r.Name != "deep" || r.Workspace != nil || r.Preset == nil || r.Settings.ThinkingLevel != "low" || r.Settings.Model != "claude-opus-5-5" {
			t.Fatalf("result = %+v, want the agent preset", r)
		}
	})

	t.Run("a stale agent preset is skipped, not replaced by the workspace one", func(t *testing.T) {
		in := base
		in.Presets = []Preset{{Name: "deep", ThinkingLevel: sp("no-such-level")}}
		r := Resolve(in)
		if r.Name != BaseName || r.Workspace != nil || len(r.Skips) != 1 || r.Skips[0].Reason != ReasonThinkingLevel {
			t.Fatalf("result = %+v, want base with the agent preset's skip", r)
		}
	})

	t.Run("another agent without an override uses the workspace preset", func(t *testing.T) {
		r := Resolve(base)
		if r.Name != "deep" || r.Workspace == nil || r.Settings.ThinkingLevel != "high" {
			t.Fatalf("result = %+v, want the workspace preset", r)
		}
	})

	t.Run("a workspace default is not applied on its own", func(t *testing.T) {
		in := base
		in.DM = nil
		w := deepPreset()
		w.IsDefault = true
		in.WorkspacePresets = []WorkspacePreset{w}
		if r := Resolve(in); r.Name != BaseName {
			t.Fatalf("result = %+v, want base", r)
		}
	})
}

func TestValidateWorkspacePreset(t *testing.T) {
	ok := deepPreset()
	if err := ValidateWorkspacePreset(ok); err != nil {
		t.Fatalf("valid preset refused: %v", err)
	}
	mut := func(f func(p *WorkspacePreset)) WorkspacePreset {
		p := deepPreset()
		f(&p)
		return p
	}
	bad := map[string]WorkspacePreset{
		"reserved name":      mut(func(p *WorkspacePreset) { p.Name = "base" }),
		"bad name":           mut(func(p *WorkspacePreset) { p.Name = "Deep Thinking" }),
		"no targets":         mut(func(p *WorkspacePreset) { p.Targets = nil }),
		"too many targets":   mut(func(p *WorkspacePreset) { p.Targets = tooMany() }),
		"no provider":        mut(func(p *WorkspacePreset) { p.Targets[0].Provider = "" }),
		"bad provider":       mut(func(p *WorkspacePreset) { p.Targets[0].Provider = "Claude Code" }),
		"unknown thinking":   mut(func(p *WorkspacePreset) { p.Targets[0].ThinkingLevel = "ludicrous" }),
		"unknown tier":       mut(func(p *WorkspacePreset) { p.Targets[0].ServiceTier = "fast" }),
		"model of wrong lab": mut(func(p *WorkspacePreset) { p.Targets[0].Model = "gpt-5.5" }),
		"unsafe context arg": mut(func(p *WorkspacePreset) { p.Targets[0].ContextArgs = []string{"--add-dir", "/"} }),
		"empty host":         mut(func(p *WorkspacePreset) { p.Targets[0].PreferredHosts = []string{" "} }),
		"duplicate host":     mut(func(p *WorkspacePreset) { p.Targets[0].PreferredHosts = []string{"a", "a"} }),
		"empty tag":          mut(func(p *WorkspacePreset) { p.RequiredTags = []string{""} }),
		"duplicate tag":      mut(func(p *WorkspacePreset) { p.RequiredTags = []string{"gpu", "gpu"} }),
		"label too long":     mut(func(p *WorkspacePreset) { p.Label = string(make([]byte, 81)) }),
	}
	for name, p := range bad {
		if err := ValidateWorkspacePreset(p); err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}

func tooMany() []Target {
	out := make([]Target, MaxTargets+1)
	for i := range out {
		out[i] = Target{Provider: "claude"}
	}
	return out
}
