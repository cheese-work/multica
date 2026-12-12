package agentpreset

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// Limits of a workspace preset.
const (
	MaxTargets       = 8
	MaxPreferredHost = 16
	MaxLabelLen      = 80
	MaxTagLen        = 64
	MaxHostLen       = 128
	MaxRequiredTags  = 16
)

// Skip reasons of a workspace preset target.
const (
	// ReasonTargetIndex: the claim asked for a target the preset does not have.
	ReasonTargetIndex = "target_index"
	// ReasonProvider: the chosen target is for another provider than the
	// claiming runtime's.
	ReasonProvider = "provider"
)

// Target is one entry of a workspace preset's ordered target list. An empty
// Model, ThinkingLevel or ServiceTier inherits the agent row; nil ContextArgs
// inherits and a non-nil empty slice clears them (same as an agent preset).
// PreferredHosts orders runtimes inside the target; it never excludes one.
type Target struct {
	Provider       string
	Model          string
	ThinkingLevel  string
	ServiceTier    string
	ContextArgs    []string
	PreferredHosts []string
}

// WorkspacePreset is one workspace_preset row. Targets are in preference
// order; RequiredTags are runtime tags every runtime of the preset must carry.
type WorkspacePreset struct {
	Name         string
	Label        string
	Targets      []Target
	RequiredTags []string
	IsDefault    bool
	UserEdited   bool
}

var (
	providerRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

// asPreset is the target seen as an agent preset, so one rule set judges both.
func (t Target) asPreset() Preset {
	p := Preset{ContextArgs: t.ContextArgs}
	if t.Model != "" {
		p.Model = &t.Model
	}
	if t.ThinkingLevel != "" {
		p.ThinkingLevel = &t.ThinkingLevel
	}
	if t.ServiceTier != "" {
		p.ServiceTier = &t.ServiceTier
	}
	return p
}

// ValidateTarget checks one target on its own: the provider shape and the
// settings the provider accepts. The lab lock needs an agent and is checked at
// claim.
func ValidateTarget(t Target) error {
	if !providerRe.MatchString(t.Provider) {
		return fmt.Errorf("target provider must match %s", providerRe)
	}
	if !agent.IsKnownThinkingValue(t.Provider, t.ThinkingLevel) {
		return fmt.Errorf("target thinking_level %q is not known for provider %q", t.ThinkingLevel, t.Provider)
	}
	if !agent.IsKnownServiceTier(t.Provider, t.ServiceTier) {
		return fmt.Errorf("target service_tier %q is not known for provider %q", t.ServiceTier, t.Provider)
	}
	if agent.ModelKnownIncompatibleWithProvider(t.Provider, t.Model) {
		return fmt.Errorf("target model %q does not fit provider %q", t.Model, t.Provider)
	}
	if err := ValidateContextArgs(t.Provider, t.ContextArgs); err != nil {
		return err
	}
	return validateUniqueTrimmed("preferred_hosts", t.PreferredHosts, MaxPreferredHost, MaxHostLen)
}

// ValidateWorkspacePreset is the create/update-time check of a workspace preset.
func ValidateWorkspacePreset(p WorkspacePreset) error {
	if err := ValidateName(p.Name); err != nil {
		return err
	}
	if len(p.Label) > MaxLabelLen {
		return fmt.Errorf("label must be at most %d characters", MaxLabelLen)
	}
	if len(p.Targets) == 0 || len(p.Targets) > MaxTargets {
		return fmt.Errorf("a preset needs 1 to %d targets, got %d", MaxTargets, len(p.Targets))
	}
	for i, t := range p.Targets {
		if err := ValidateTarget(t); err != nil {
			return fmt.Errorf("target %d: %w", i, err)
		}
	}
	return validateUniqueTrimmed("required_tags", p.RequiredTags, MaxRequiredTags, MaxTagLen)
}

func validateUniqueTrimmed(field string, vals []string, maxCount, maxLen int) error {
	if len(vals) > maxCount {
		return fmt.Errorf("%s allows at most %d entries", field, maxCount)
	}
	seen := make(map[string]bool, len(vals))
	for _, v := range vals {
		if v == "" || strings.TrimSpace(v) != v || len(v) > maxLen {
			return fmt.Errorf("%s entries must be non-empty, trimmed and at most %d characters", field, maxLen)
		}
		if seen[v] {
			return fmt.Errorf("%s has a duplicate entry %q", field, v)
		}
		seen[v] = true
	}
	return nil
}

// resolveWorkspace judges the target the claim chose. A target that cannot run
// for this claim is a skip, never an error: the run falls through to the next
// level.
func resolveWorkspace(in Input, level Source, w WorkspacePreset, skips []Skip) (Result, []Skip, bool) {
	skip := func(reason string) (Result, []Skip, bool) {
		return Result{}, append(skips, Skip{Level: level, Name: w.Name, Reason: reason}), false
	}
	if in.TargetIndex < 0 || in.TargetIndex >= len(w.Targets) {
		return skip(ReasonTargetIndex)
	}
	t := w.Targets[in.TargetIndex]
	if t.Provider != in.Agent.Provider {
		return skip(ReasonProvider)
	}
	settings, reason := Effective(in.Agent, in.Labs, t.asPreset())
	if reason != "" {
		return skip(reason)
	}
	return Result{Name: w.Name, Source: level, Workspace: &w, TargetIndex: in.TargetIndex, Settings: settings, Skips: skips}, skips, true
}
