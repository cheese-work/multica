// Package capability resolves the effective subagent capability of one run
// (CHE-12303, plan CHE-12267 r4 sections 3.1-3.3 and 4.2).
//
// Four layers decide the answer and deny wins:
//
//	L1 provider ceiling   built-in table (this package)
//	L2 workspace ledger   rules, any matching deny wins
//	L3 agent and preset   inherit/on/off/deny and max_subagents
//	L4 per-run override   DM /swarm, member-added swarm label
//
// Resolve is a pure function: no I/O, no clock, no globals read besides the
// built-in tables. It does not import the handler or daemon packages and is
// not wired into the claim path yet.
package capability

// Provider is the claiming runtime's provider, for example "claude".
type Provider string

// Providers with a defined L1 behaviour.
const (
	ProviderClaude      Provider = "claude"
	ProviderCodex       Provider = "codex"
	ProviderAntigravity Provider = "antigravity"
)

// Surface is where a run was started.
type Surface string

// Surfaces. Wildcard is valid only inside an L2 rule.
const (
	SurfaceIssue     Surface = "issue"
	SurfaceAutopilot Surface = "autopilot"
	SurfaceDM        Surface = "dm"
	Wildcard                 = "*"
)

// Layer names the layer that produced a stamp value.
type Layer string

const (
	LayerL1 Layer = "L1"
	LayerL2 Layer = "L2"
	LayerL3 Layer = "L3"
	LayerL4 Layer = "L4"
)

// Value is the resolved state of a feature.
type Value string

const (
	ValueOn  Value = "on"
	ValueOff Value = "off"
	// ValueInherit means the provider is not controlled: no stamp field,
	// today's behaviour (plan 2, "Controlled providers").
	ValueInherit Value = "inherit"
)

// Source refs that are not an L2 rule index.
const (
	RefNotAllowed          = "l1_not_allowed"
	RefDefault             = "l1_default"
	RefNotControllable     = "not_controllable"
	RefInherit             = "inherit"
	RefRuntimeGuardPending = "runtime_guard_pending"
	RefMaxZero             = "max_subagents_0"
	RefAgent               = "agent"
	RefAgentDeny           = "agent_deny"
	RefPreset              = "preset"
	RefDMOverride          = "dm_override"
	RefLabelOn             = "label:swarm:on"
	RefLabelOff            = "label:swarm:off"
)

// MaxSubagentsLimit is the largest max_subagents a stamp carries.
const MaxSubagentsLimit = 16

// Effect is the effect of an L2 rule.
type Effect string

const (
	EffectAllow Effect = "allow"
	EffectDeny  Effect = "deny"
)

// Rule is one L2 workspace ledger rule. Surface and Provider may be Wildcard.
type Rule struct {
	Surface  string
	Provider string
	Effect   Effect
	Reason   string
}

// AgentValue is the L3 agent subagents value. The empty string means absent.
type AgentValue string

const (
	AgentAbsent  AgentValue = ""
	AgentInherit AgentValue = "inherit"
	AgentOn      AgentValue = "on"
	AgentOff     AgentValue = "off"
	AgentDeny    AgentValue = "deny"
)

// Override is an on/off request. The empty string means none.
type Override string

const (
	OverrideNone Override = ""
	OverrideOn   Override = "on"
	OverrideOff  Override = "off"
)

// Label is an issue label. ByMember is true only when a workspace member
// added it; labels added by an agent never count (plan 0, item 7).
type Label struct {
	Name     string
	ByMember bool
}

// Label names that carry an L4 override.
const (
	LabelSwarmOn  = "swarm:on"
	LabelSwarmOff = "swarm:off"
)

// Input is everything Resolve reads. Stored values are pointers or empty
// strings when absent; Resolve applies the built-in role and preset defaults
// only for absent values (plan 3.3).
type Input struct {
	Provider Provider
	Surface  Surface

	Rules []Rule // L2, in stored order

	AgentSeedKey    string     // G4 seed_key, "" when the agent has none
	AgentSubagents  AgentValue // L3 stored value
	AgentMax        *int       // L3 stored max_subagents
	PresetSeedName  string     // G4 preset seed name, "" when none
	PresetSubagents Override   // L3 stored preset value
	PresetMax       *int       // L3 stored preset max_subagents

	DMOverride Override // L4 /swarm on|off, honoured only on the dm surface
	Labels     []Label  // L4 issue labels
}

// Subagents is the resolved subagents state.
type Subagents struct {
	Value Value `json:"value"`
	// Max is the worker count ceiling. Nil means no ceiling (Claude with no
	// stored max); it is always nil when Value is not on.
	Max         *int   `json:"max,omitempty"`
	SourceLayer Layer  `json:"source_layer"`
	SourceRef   string `json:"source_ref"`
	// Deny is true when a hard deny (L1, L2 or L3) produced Value.
	Deny bool `json:"deny"`
	// Reason is the reason of the deciding L2 rule, when it has one.
	Reason string `json:"reason,omitempty"`
}

// Stamp is the effective capability stamp. Teams is always off in v1 and has
// no input.
type Stamp struct {
	Subagents Subagents `json:"subagents"`
	Teams     Value     `json:"teams"`
}
