package workflowlint

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

// Agent is what the agent and runtime rules need to know about one handler
// agent. The caller reads it from the database; this package does no I/O.
type Agent struct {
	Provider       string // runtime provider, for example "codex"
	Model          string // agent model, may be empty
	RuntimeID      string
	RuntimeVersion string // as the runtime reports it, for example "codex-cli 0.155.1"
	RuntimeOnline  bool
	Archived       bool
	Paused         bool // scheduling paused
	Hidden         bool // the caller may not see this agent or its runtime
	// SandboxIsolated is the runtime's reported daemon_sandbox.isolated; nil
	// when the runtime reports none (legacy or offline runtimes). WF016 reads it.
	SandboxIsolated *bool
	// Presets are the names of the agent's presets; nil when the caller did
	// not load them (WF017 skips), non-nil and empty when it has none.
	Presets []string
}

// Usage says where a workflow is used (WF013).
type Usage struct {
	Projects             int
	ReferencedByWorkflow bool // another workflow's sub-workflow step names it
}

// Env is the outside state a lint run may look at. The zero value lints the
// structure only: each nil field turns its rules off.
type Env struct {
	// Agents holds every agent the workflow's handlers name, by handler ID.
	// An ID missing from a non-nil map is a deleted agent. Nil skips WF004-006.
	Agents map[string]Agent
	// Live turns on WF012, which reads runtime state that is stale at save time.
	Live bool
	// Usage turns on WF013. Nil skips it.
	Usage *Usage
	// Statuses is the workspace status catalog, status key to display name.
	// It turns on WF009 and WF010, which read step instructions. Nil skips them.
	Statuses map[string]string
	// AuthorRoutes is the set of issue types capability_routing names an
	// author for. It turns on WF015. Nil skips it; an empty map means the
	// workspace routes no author.
	AuthorRoutes map[string]bool
	// PRMergeStatus is the workspace's pr_merge_status: the status key a merged
	// PR moves its issue to. The setting enters that step, not an edge (the
	// save contract even refuses a pr.merged edge while it is set), so WF008
	// does not call the step unreachable. Empty or "none" changes nothing.
	PRMergeStatus string
	// Workflows holds every workflow of the workspace by id, with the state a
	// sub-workflow reference depends on. It turns on the sub-workflow half of
	// WF016. Nil skips it.
	Workflows map[string]WorkflowRef
	// AuthorAgents maps each agent capability_routing names as an author to the
	// issue types it authors, and RouterAgents maps each Router agent to its
	// role ("primary", "fallback" or "overrides.<key>"). Both turn on WF018;
	// nil skips it.
	AuthorAgents map[string][]string
	RouterAgents map[string]string
}

// WorkflowRef is what a sub-workflow reference needs to know about the
// workflow it names. The caller builds it with RefOf.
type WorkflowRef struct {
	// Retired: the workflow can never run a step. Its stored steps do not
	// decode, or every agent that handles one of its steps is archived.
	Retired bool
	// Paused: the workflow cannot run a step for now. Every agent that handles
	// one of its steps is scheduling-paused or archived, and one is only paused.
	Paused bool
}

// RefOf reads the state of a workflow from its definition and the agents the
// caller loaded. A nil def is a workflow whose steps do not decode. A step with
// any handler other than a concrete agent keeps the workflow live. Agents the
// caller may not see (Hidden) and agents it did not load count as live, so a
// reference is never flagged on facts the caller cannot read.
func RefOf(def *issueworkflow.Definition, agents map[string]Agent) WorkflowRef {
	if def == nil {
		return WorkflowRef{Retired: true}
	}
	var handlers, archived, paused int
	for _, s := range def.Steps {
		if s.Handler.Type == "" || s.Handler.Type == issueworkflow.HandlerNone {
			continue
		}
		if s.Handler.Type != issueworkflow.HandlerAgent || s.Handler.ID == "" {
			// A person, a squad, or a dynamic handler (author, reviewer,
			// project lead, ...) resolves at run time and can run the
			// step, so the workflow is neither retired nor paused.
			return WorkflowRef{}
		}
		handlers++
		a, ok := agents[s.Handler.ID]
		switch {
		case ok && !a.Hidden && a.Archived:
			archived++
		case ok && !a.Hidden && a.Paused:
			paused++
		}
	}
	switch {
	case handlers > 0 && archived == handlers:
		return WorkflowRef{Retired: true}
	case handlers > 0 && archived+paused == handlers:
		return WorkflowRef{Paused: true}
	}
	return WorkflowRef{}
}

// The two JSON files below are the only place that names a qualified runtime
// or a lab. A change to either is a reviewed PR (CHE-3658).

//go:embed qualified_runtimes.json
var qualifiedJSON []byte

//go:embed lab_map.json
var labJSON []byte

type qualifiedEntry struct {
	Version   string `json:"version"`              // exact "1.5.27", minor wildcard "1.5.x", or range ">=1.5.27 <1.6.0"
	RuntimeID string `json:"runtime_id,omitempty"` // empty: any runtime of the provider
	Note      string `json:"note,omitempty"`
}

// qualifiedRuntimes lists, per provider, the runtime versions that were
// qualified to write. Only recorded qualifications belong here. An empty
// runtime_id means any runtime of the provider.
type qualifiedRuntimes map[string][]qualifiedEntry

var qualified = mustLoad[qualifiedRuntimes](qualifiedJSON)

type labMap struct {
	Providers     map[string]string `json:"providers"`
	ModelPrefixes map[string]string `json:"model_prefixes"`
}

var labs = mustLoad[labMap](labJSON)

// sandbox_compat.json is the reviewed list of providers whose runtime cannot
// run in the daemon's isolated sandbox (WF016, CHE-12607). A provider that is
// not listed is not checked. A change to the file is a reviewed PR.
//
//go:embed sandbox_compat.json
var sandboxJSON []byte

type sandboxEntry struct {
	Isolated string `json:"isolated"` // "incompatible": the provider cannot run isolated
	Note     string `json:"note,omitempty"`
}

type sandboxCompat struct {
	Providers map[string]sandboxEntry `json:"providers"`
}

var sandboxCompatByProvider = mustLoad[sandboxCompat](sandboxJSON)

// isolatedIncompatible reports whether provider is listed as unable to run in
// an isolated sandbox.
func (c sandboxCompat) isolatedIncompatible(provider string) (sandboxEntry, bool) {
	e, ok := c.Providers[strings.ToLower(provider)]
	return e, ok && e.Isolated == "incompatible"
}

func mustLoad[T any](b []byte) T {
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		panic(fmt.Sprintf("workflowlint: embedded config: %v", err))
	}
	return v
}

var versionRe = regexp.MustCompile(`\d+(?:\.\d+)+`)

// version pulls the version number out of what a runtime reports.
func version(reported string) string { return versionRe.FindString(reported) }

// versionParts splits "1.5.27" into [1 5 27]. It reports false for anything
// that is not dot-separated unsigned integers.
func versionParts(v string) ([]int, bool) {
	if v == "" {
		return nil, false
	}
	var out []int
	for _, p := range strings.Split(v, ".") {
		n, err := strconv.ParseUint(p, 10, 31)
		if err != nil {
			return nil, false
		}
		out = append(out, int(n))
	}
	return out, true
}

// compareVersions orders two part lists; a missing part counts as 0.
func compareVersions(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// versionMatches reports whether the reported version v satisfies a qualified
// version pattern (CHE-12194). A pattern is one of:
//
//	"1.5.27"          an exact pin
//	"1.5.x"           any version whose leading parts are 1.5 and that has a further part
//	">=1.5.27 <1.6.0" a lower bound (inclusive) and an upper bound (exclusive)
//
// Anything else, including "*", never matches (fail closed).
func versionMatches(pattern, v string) bool {
	if v == "" {
		return false
	}
	if pattern == v {
		return true
	}
	got, ok := versionParts(v)
	if !ok {
		return false
	}
	if prefix, found := strings.CutSuffix(pattern, ".x"); found {
		want, ok := versionParts(prefix)
		if !ok || len(got) <= len(want) {
			return false
		}
		return compareVersions(got[:len(want)], want) == 0
	}
	f := strings.Fields(pattern)
	if len(f) != 2 {
		return false
	}
	lo, okLo := strings.CutPrefix(f[0], ">=")
	hi, okHi := strings.CutPrefix(f[1], "<")
	if !okLo || !okHi {
		return false
	}
	loP, ok1 := versionParts(lo)
	hiP, ok2 := versionParts(hi)
	if !ok1 || !ok2 {
		return false
	}
	return len(got) >= len(loP) && compareVersions(got, loP) >= 0 && compareVersions(got, hiP) < 0
}

// qualifies reports whether the agent's runtime may write. It fails closed:
// a provider with no entry, or no entry whose version pattern matches the
// reported version, is not qualified. A bare version is an exact pin.
func (q qualifiedRuntimes) qualifies(a Agent) bool {
	v := version(a.RuntimeVersion)
	for _, e := range q[a.Provider] {
		if versionMatches(e.Version, v) && (e.RuntimeID == "" || e.RuntimeID == a.RuntimeID) {
			return true
		}
	}
	return false
}

// of returns the agent's lab. The model decides first, since one provider can
// run models of any lab; the provider decides when the model is unknown.
func (m labMap) of(a Agent) (string, bool) {
	model := strings.ToLower(a.Model)
	for prefix, lab := range m.ModelPrefixes {
		if strings.HasPrefix(model, prefix) {
			return lab, true
		}
	}
	lab, ok := m.Providers[strings.ToLower(a.Provider)]
	return lab, ok
}

// LintWith is Lint plus the agent, runtime and usage rules (WF004-006, 009, 010, 012, 013, 015-018).
func LintWith(def issueworkflow.Definition, env Env) []Finding {
	l := linter{def: def, env: env, reached: reachedStatuses(def)}
	for _, s := range def.Steps {
		l.lintStep(s)
		l.lintHandler(s, env)
		l.lintInstructions(s, env)
		l.lintAuthor(s, env)
		l.lintSandboxAndRefs(s, env)
		l.lintPreset(s, env)
	}
	l.lintRouterOverlap(env)
	l.lintRunBudget()
	l.lintLabs(env)
	l.lintUsage(env)
	return l.findings
}

// lintHandler runs WF004, WF005 and WF012 on a step's agent handler.
func (l *linter) lintHandler(s issueworkflow.Step, env Env) {
	if env.Agents == nil || s.Handler.Type != issueworkflow.HandlerAgent || s.Handler.ID == "" {
		return
	}
	a, ok := env.Agents[s.Handler.ID]
	if ok && a.Hidden {
		return // the caller may not learn this agent's runtime or state
	}
	switch {
	case !ok:
		l.add("WF004", LevelError, &s, fmt.Sprintf("The agent %q of %q does not exist.", s.Handler.ID, s.StatusKey),
			"Pick a live agent as the handler.")
		return
	case a.Archived:
		l.add("WF004", LevelError, &s, fmt.Sprintf("The agent of %q is archived.", s.StatusKey), "Pick a live agent as the handler.")
	case a.Paused:
		l.add("WF004", LevelError, &s, fmt.Sprintf("The agent of %q has scheduling paused, so it never claims a run.", s.StatusKey),
			"Resume scheduling for the agent or pick another agent.")
	}
	if !qualified.qualifies(a) {
		l.add("WF005", LevelError, &s, fmt.Sprintf("The %s runtime of %q (version %q) is not write-qualified.", a.Provider, s.StatusKey, a.RuntimeVersion),
			"Pick an agent on a qualified runtime, or qualify the runtime in qualified_runtimes.json by a reviewed PR.")
	}
	if env.Live && !a.RuntimeOnline {
		l.add("WF012", LevelWarning, &s, fmt.Sprintf("The runtime of %q is offline.", s.StatusKey), "Bring the runtime online or pick another agent.")
	}
}

// agentReview is the custom status key of the agent review step.
const agentReview = "agent_review"

// lintLabs is WF006 (RGS-1): the author and the reviewer must come from
// different labs. It only looks at workflows that have both an in_progress and
// an agent_review step, each with a concrete agent. An unknown lab warns.
func (l *linter) lintLabs(env Env) {
	author, review := l.agentOf(issuestatus.InProgress, env), l.agentOf(agentReview, env)
	if author == nil || review == nil {
		return
	}
	rs := l.stepOf(agentReview)
	la, okA := labs.of(*author)
	lr, okR := labs.of(*review)
	switch {
	case !okA || !okR:
		l.add("WF006", LevelWarning, rs, "lab unknown for the in_progress or agent_review agent, so RGS-1 is not checked.",
			"Add the provider or model to lab_map.json by a reviewed PR.")
	case la == lr:
		l.add("WF006", LevelError, rs, fmt.Sprintf("in_progress and agent_review are both handled by %s agents (RGS-1).", la),
			"Give agent_review a handler from a different lab than in_progress.")
	}
}

func (l *linter) stepOf(key string) *issueworkflow.Step {
	for i := range l.def.Steps {
		if l.def.Steps[i].StatusKey == key {
			return &l.def.Steps[i]
		}
	}
	return nil
}

// agentOf returns the agent handling the step, or nil when the step is
// missing, has no concrete agent, or the agent is unknown to env.
func (l *linter) agentOf(key string, env Env) *Agent {
	s := l.stepOf(key)
	if s == nil || env.Agents == nil || s.Handler.Type != issueworkflow.HandlerAgent {
		return nil
	}
	a, ok := env.Agents[s.Handler.ID]
	if !ok || a.Hidden {
		return nil
	}
	return &a
}

// lintUsage is WF013. The Default workflow is used by every project that picks none.
func (l *linter) lintUsage(env Env) {
	if u := env.Usage; u != nil && u.Projects == 0 && !u.ReferencedByWorkflow && !l.def.IsDefault {
		l.add("WF013", LevelInfo, nil, "No project uses this workflow and no other workflow refers to it.",
			"Attach it to a project or delete it.")
	}
}

// lintAuthor is WF015: an author step hands off only when the issue already
// has an author or capability_routing names one for its type, so with no
// routing an issue entering the step is assigned to nobody (CHE-7677).
func (l *linter) lintAuthor(s issueworkflow.Step, env Env) {
	if env.AuthorRoutes == nil || s.Handler.Type != issueworkflow.HandlerAuthor || len(env.AuthorRoutes) > 0 {
		return
	}
	l.add("WF015", LevelWarning, &s, fmt.Sprintf("%q hands off to the author, but capability_routing names no author, so a new issue entering it has no assignee.", s.StatusKey),
		"Set capability_routing for the issue types this workflow serves, or pick a concrete handler.")
}

// lintSandboxAndRefs is WF016 (CHE-12607), two checks on what a step depends on
// outside its own definition:
//
//   - the handler agent's runtime reports daemon_sandbox.isolated=true while
//     sandbox_compat.json lists its provider as unable to run isolated, so every
//     run of the step fails at launch;
//   - a sub-workflow step names a workflow that no longer exists, is retired
//     (its steps do not decode or all its agents are archived) or is paused
//     (all its agents have scheduling paused).
//
// Both skip when the caller supplies no facts (nil SandboxIsolated, nil
// Workflows) or may not see the agent.
func (l *linter) lintSandboxAndRefs(s issueworkflow.Step, env Env) {
	if env.Agents != nil && s.Handler.Type == issueworkflow.HandlerAgent && s.Handler.ID != "" {
		if a, ok := env.Agents[s.Handler.ID]; ok && !a.Hidden && a.SandboxIsolated != nil && *a.SandboxIsolated {
			if entry, bad := sandboxCompatByProvider.isolatedIncompatible(a.Provider); bad {
				l.add("WF016", LevelError, &s, fmt.Sprintf("The %s runtime of %q runs in an isolated sandbox, which sandbox_compat.json lists as incompatible with this provider.", a.Provider, s.StatusKey),
					"Pick an agent on a runtime that runs unisolated, or turn the daemon sandbox isolation off for this runtime. "+entry.Note)
			}
		}
	}
	if env.Workflows == nil || s.SubWorkflow == nil {
		return
	}
	ref, exists := env.Workflows[s.SubWorkflow.WorkflowID]
	switch {
	case !exists:
		l.add("WF016", LevelError, &s, fmt.Sprintf("The sub-workflow of %q names workflow %q, which does not exist.", s.StatusKey, s.SubWorkflow.WorkflowID),
			"Point the step at a workflow that exists, or remove the sub-workflow.")
	case ref.Retired:
		l.add("WF016", LevelError, &s, fmt.Sprintf("The sub-workflow of %q names workflow %q, which is retired: its steps do not decode or every agent handling them is archived.", s.StatusKey, s.SubWorkflow.WorkflowID),
			"Point the step at a live workflow, or remove the sub-workflow.")
	case ref.Paused:
		l.add("WF016", LevelWarning, &s, fmt.Sprintf("The sub-workflow of %q names workflow %q, which is paused: every agent handling its steps has scheduling paused or is archived, so it starts no run.", s.StatusKey, s.SubWorkflow.WorkflowID),
			"Resume scheduling for its agents, or point the step at another workflow.")
	}
}
