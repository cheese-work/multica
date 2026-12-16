package issueworkflow

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/issuestatus"
)

// Edges are the exits of a workflow step (CHE-2030). Each edge names the
// status an issue moves to and the guard that must hold. Guards on PR facts
// are level-triggered: on step entry every edge is checked against the stored
// facts at once, so a PR that merged before entry fires now.
const (
	MaxEdgesPerStep = 8
	MaxEdgeTimeout  = 30 * 24 * time.Hour
	minEdgeTimeout  = time.Minute
)

const (
	GuardAgentDone        = "agent_done"
	GuardAgentVerdict     = "agent_verdict"
	GuardPRChecksGreen    = "pr.checks_green"
	GuardPRChecksRed      = "pr.checks_red"
	GuardPRChecksInfraRed = "pr.checks_infra_red"
	GuardPRChecksFlaky    = "pr.checks_flaky"
	GuardPRReady          = "pr.ready"
	GuardPRMerged         = "pr.merged"
	GuardPRClosedUnmerged = "pr.closed_unmerged"
	GuardPRReviewChanges  = "pr.review_changes_requested"
	GuardPRReviewApproved = "pr.review_approved"
	GuardPRNoneOpen       = "pr.none_open"
	GuardChildrenDone     = "children_done"
	GuardIssueStatus      = "issue_status"
	GuardWebhook          = "webhook"
	GuardAdoptionLinked   = "adoption_linked"
	GuardUpstreamChecked  = "upstream_checked"
	GuardRootIssue        = "root_issue"
	// GuardHumanDone holds once a member's live decision on the issue chose done
	// (CHE-9259). The engine applies it like any fact edge.
	GuardHumanDone = "human_done"
	// GuardPRAllMerged holds when the issue has a linked PR, every linked PR is
	// merged and none is open. It is an agent exit: the agent asks for the move
	// and the guard is checked then, so the engine never moves on it.
	GuardPRAllMerged = "pr.all_merged"
	// GuardPlugin is plugin(<plugin key>, <hook key>): an entry gate whose
	// verdict a guard hook gives. It is entry only; the host calls the hook
	// before the write transaction and consumes the verdict under the locks.
	GuardPlugin = "plugin"
)

// GuardIntakeSimple and GuardQAProof are in intake.go, GuardRedProof is in
// red_proof.go; GuardIntakePO and
// GuardOutcomeMeasured are in po_gates.go.

// Edge is one exit of a step. Timeout and OnTimeout are required for guards
// on PR facts: a PR that never changes must not park an issue forever.
type Edge struct {
	To        string `json:"to"`
	Guard     string `json:"guard"`
	OnTimeout string `json:"on_timeout,omitempty"`
	Timeout   string `json:"timeout,omitempty"`
}

// Guard is a parsed guard expression.
type Guard struct {
	Kind string
	Args []string
}

var guardArity = map[string]int{
	GuardAgentDone: 0, GuardAgentVerdict: 1, GuardPRChecksGreen: 0, GuardPRChecksRed: 0, GuardPRChecksInfraRed: 0, GuardPRChecksFlaky: 0, GuardPRReady: 0,
	GuardPRMerged: 0, GuardPRClosedUnmerged: 0, GuardPRReviewChanges: 0, GuardPRReviewApproved: 0, GuardPRNoneOpen: 0, GuardChildrenDone: 0, GuardIssueStatus: 2,
	GuardWebhook: 1, GuardAdoptionLinked: 0, GuardUpstreamChecked: 0,
	GuardIntakeSimple: 0, GuardQAProof: 0, GuardRedProof: 0, GuardIntakePO: 0, GuardOutcomeMeasured: 0, GuardRootIssue: 0, GuardHumanDone: 0, GuardPRAllMerged: 0, GuardPlugin: 2,
}

// webhookNameRe is the endpoint name a webhook guard may reference.
var webhookNameRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// ParseGuard parses "kind" or "kind(arg, ...)".
func ParseGuard(s string) (Guard, error) {
	s = strings.TrimSpace(s)
	kind, rest, hasArgs := strings.Cut(s, "(")
	arity, known := guardArity[kind]
	if !known {
		return Guard{}, fmt.Errorf("unknown guard %q", s)
	}
	var args []string
	if hasArgs {
		inner, closed := strings.CutSuffix(rest, ")")
		if !closed {
			return Guard{}, fmt.Errorf("guard %q is missing its closing parenthesis", s)
		}
		for _, a := range strings.Split(inner, ",") {
			args = append(args, strings.TrimSpace(a))
		}
	}
	if len(args) != arity || strings.Contains(strings.Join(args, ""), ")") {
		return Guard{}, fmt.Errorf("guard %q takes %d argument(s)", kind, arity)
	}
	if kind == GuardAgentVerdict && args[0] != "PASS" && args[0] != "CHANGES" {
		return Guard{}, fmt.Errorf("agent_verdict takes PASS or CHANGES, not %q", args[0])
	}
	if kind == GuardWebhook && !webhookNameRe.MatchString(args[0]) {
		return Guard{}, fmt.Errorf("webhook takes an endpoint name of 1-32 chars from a-z, 0-9, _ and -, not %q", args[0])
	}
	for _, a := range args {
		if a == "" {
			return Guard{}, fmt.Errorf("guard %q has an empty argument", s)
		}
	}
	return Guard{Kind: kind, Args: args}, nil
}

// needsTimeout reports whether a guard waits on an outside fact.
func (g Guard) needsTimeout() bool {
	return (strings.HasPrefix(g.Kind, "pr.") && g.Kind != GuardPRAllMerged) || g.Kind == GuardWebhook
}

// agentConditional reports whether the guard gates an agent's own status
// write on stored facts: the agent asks and the facts decide.
func (g Guard) agentConditional() bool { return g.Kind == GuardPRAllMerged }

// opensAgentExit reports whether the guard, when it holds, lets an agent make
// the move: the conditional guards, and human_done, which the engine also applies.
func (g Guard) opensAgentExit() bool { return g.agentConditional() || g.Kind == GuardHumanDone }

// readsFacts reports whether stored facts decide the guard; the agent guards
// are decided by the agent's own status write.
func (g Guard) readsFacts() bool {
	return g.Kind != GuardAgentDone && g.Kind != GuardAgentVerdict && !g.agentConditional()
}

// EdgesOf returns a step's exits: its own edges, or else the ones its legacy
// fields stand for. Stored workflows are not rewritten, so in-flight issues
// and old clients keep working.
func (d Definition) EdgesOf(key string) []Edge {
	step, ok := d.Step(key)
	if !ok {
		return nil
	}
	if len(step.Edges) > 0 {
		return step.Edges
	}
	var edges []Edge
	if next := d.NextStatus(key); next != "" && step.NextStatusKey != "" {
		edges = append(edges, Edge{To: next, Guard: GuardAgentDone})
	}
	if step.BackStatusKey != "" {
		edges = append(edges, Edge{To: step.BackStatusKey, Guard: GuardAgentVerdict + "(CHANGES)"})
	}
	if next := d.NextStatus(key); step.AdvanceOnCIGreen && next != "" {
		edges = append(edges, Edge{To: next, Guard: GuardPRChecksGreen})
	}
	return edges
}

// normalizeEdges trims edge fields.
func normalizeEdges(edges []Edge) []Edge {
	if len(edges) == 0 {
		return nil
	}
	out := make([]Edge, len(edges))
	for i, e := range edges {
		out[i] = Edge{
			To: strings.TrimSpace(e.To), Guard: strings.TrimSpace(e.Guard),
			OnTimeout: strings.TrimSpace(e.OnTimeout), Timeout: strings.TrimSpace(e.Timeout),
		}
	}
	return out
}

// validateEdges checks a step's explicit edges against its workflow.
func validateEdges(s Step, def Definition) error {
	if len(s.Edges) > MaxEdgesPerStep {
		return invalid("a step can have at most %d edges", MaxEdgesPerStep)
	}
	for _, e := range s.Edges {
		if e.To == s.StatusKey || !def.Has(e.To) {
			return invalid("edge target %q is not another status of this workflow", e.To)
		}
		g, err := ParseGuard(e.Guard)
		if err != nil {
			return invalid("%v", err)
		}
		if g.Kind == GuardAdoptionLinked || g.Kind == GuardUpstreamChecked || g.Kind == GuardIntakeSimple || g.Kind == GuardQAProof || g.Kind == GuardRedProof || g.Kind == GuardIntakePO || g.Kind == GuardOutcomeMeasured || g.Kind == GuardPRNoneOpen || g.Kind == GuardRootIssue || g.Kind == GuardPlugin {
			return invalid("%s is an entry gate, not an edge guard", g.Kind)
		}
		if g.Kind == GuardPRChecksGreen && !CanAdvanceOnCIGreen(s.StatusKey) {
			return invalid("issues in %q cannot advance on CI green", s.StatusKey)
		}
		if !g.needsTimeout() {
			continue
		}
		d, err := time.ParseDuration(e.Timeout)
		if err != nil || d < minEdgeTimeout || d > MaxEdgeTimeout {
			return invalid("edge %q needs a timeout between %s and %s, e.g. \"72h\"", e.Guard, minEdgeTimeout, MaxEdgeTimeout)
		}
		switch {
		case e.OnTimeout == "" && !def.Has(issuestatus.Blocked):
			return invalid("edge %q needs on_timeout: this workflow has no blocked status", e.Guard)
		case e.OnTimeout != "" && (e.OnTimeout == s.StatusKey || !def.Has(e.OnTimeout)):
			return invalid("on_timeout %q is not another status of this workflow", e.OnTimeout)
		}
	}
	return nil
}

// PRFact is what a guard needs to know about one linked PR. State is open,
// draft, merged or closed. HeadFresh is true when the checks snapshot belongs
// to the PR's newest head.
type PRFact struct {
	State        string
	ChecksRollup string
	HeadFresh    bool
	// HeadSHA is the head the checks snapshot belongs to when HeadFresh.
	HeadSHA string
	// PRHead is the PR's own newest head, whether or not a checks snapshot
	// has caught up with it.
	PRHead string
	// Review is the latest human review decision on the PR's current head:
	// approved, changes_requested, or empty.
	Review string
	// RedCause says why the checks are red (CHE-3257): "pr" (a required check
	// fails on this head and not on the base), "infra" (a required red is also
	// red on the base, or green on a re-run of this head), "optional" (only
	// non-required checks fail), "unknown" (the cause could not be read). Empty
	// means no per-check evidence is stored; the red is then the PR's. "flaky"
	// marks a green snapshot whose required check was red earlier on this same
	// head and passed on a rerun.
	RedCause string
	// Ref names the PR for a person reading a refusal, such as owner/repo#12.
	Ref string
}

// Facts are the stored facts guards are checked against. PRs cover the issue
// and its children. IssueStatuses is keyed by the issue identifier a guard
// names.
type Facts struct {
	PRs          []PRFact
	ChildrenDone bool
	// OpenChildren is true while any direct child is outside the done and
	// closed categories. pr.checks_green waits on it (CHE-6466): a parent
	// with an open sub-issue stays on its step.
	OpenChildren  bool
	IssueStatuses map[string]string
	// Webhooks holds the names of this step's webhook endpoints that received
	// a success call at or after the issue entered the step.
	Webhooks map[string]bool
	// Adoption is what the adoption_linked entry gate reads; nil when no
	// such gate asked for it.
	Adoption *AdoptionFacts
	// Intake and QA are what the intake_simple and qa_proof entry gates read;
	// nil when no such gate asked for them.
	Intake *IntakeFacts
	QA     *QAFacts
	// RED is what the red_proof entry gate reads; nil when no such gate asked.
	RED *REDFacts
	// IntakePO and Outcome are what the intake_po and outcome_measured entry
	// gates read; nil when no such gate asked for them.
	IntakePO *POIntakeFacts
	Outcome  *OutcomeFacts
	// HasParent is what the root_issue entry gate reads (CHE-6831).
	HasParent bool
	// Plugin holds the verdict of each plugin entry gate, keyed by
	// PluginGateKey. The host fills it from the guard hook's answer.
	Plugin map[string]PluginVerdict
	// HumanDone is what the human_done guard reads: a member's live decision on
	// this issue chose done.
	HumanDone bool
	// ReadyForReview is the author's ready marker on the issue (CHE-5741). A
	// draft PR is the author's early push, so pr.checks_green holds for it only
	// once the author set the marker.
	ReadyForReview bool
}

// ChecksGreen reports whether p is an open PR whose newest head has green
// checks, which is what pr.checks_green asks of a PR. A draft PR also needs the
// author's ready marker.
func (f Facts) ChecksGreen(p PRFact) bool {
	return p.open() && p.HeadFresh && p.ChecksRollup == "SUCCESS" && (p.State != "draft" || f.ReadyForReview)
}

// FirstMatch returns the first edge, in list order, whose guard holds for the
// facts. Agent guards are decided by the agent's own status write, never by
// facts, so they do not match here.
func FirstMatch(edges []Edge, f Facts) (Edge, bool) {
	for _, e := range edges {
		if g, err := ParseGuard(e.Guard); err == nil && f.holds(g) {
			return e, true
		}
	}
	return Edge{}, false
}

func (f Facts) holds(g Guard) bool {
	switch g.Kind {
	case GuardPRChecksGreen:
		return f.anyPR(f.ChecksGreen) && !f.OpenChildren
	case GuardPRChecksRed:
		return f.anyPR(func(p PRFact) bool { return p.red() && (p.RedCause == "" || p.RedCause == "pr") })
	case GuardPRChecksInfraRed:
		return f.anyPR(func(p PRFact) bool { return p.red() && p.RedCause == "infra" })
	case GuardPRChecksFlaky:
		return f.anyPR(func(p PRFact) bool {
			return p.open() && p.HeadFresh && p.ChecksRollup == "SUCCESS" && p.RedCause == "flaky"
		})
	case GuardPRReady:
		return f.anyPR(func(p PRFact) bool { return p.State == "open" })
	case GuardPRNoneOpen:
		return !f.anyPR(PRFact.open)
	case GuardPRMerged:
		return f.anyPR(func(p PRFact) bool { return p.State == "merged" }) && !f.anyPR(PRFact.open)
	case GuardPRClosedUnmerged:
		return f.anyPR(func(p PRFact) bool { return p.State == "closed" }) && !f.anyPR(func(p PRFact) bool { return p.open() || p.State == "merged" })
	case GuardPRReviewChanges:
		return f.anyPR(func(p PRFact) bool { return p.open() && p.Review == "changes_requested" })
	case GuardPRReviewApproved:
		// One PR asking for changes outweighs another PR's approval.
		return f.anyPR(func(p PRFact) bool { return p.open() && p.Review == "approved" }) &&
			!f.anyPR(func(p PRFact) bool { return p.open() && p.Review == "changes_requested" })
	case GuardChildrenDone:
		return f.ChildrenDone
	case GuardIssueStatus:
		return f.IssueStatuses[g.Args[0]] == g.Args[1]
	case GuardWebhook:
		return f.Webhooks[g.Args[0]]
	case GuardRootIssue:
		return !f.HasParent
	case GuardHumanDone:
		return f.HumanDone
	case GuardPRAllMerged:
		return len(f.PRs) > 0 && !f.anyPR(func(p PRFact) bool { return p.State != "merged" })
	case GuardAdoptionLinked:
		return f.Adoption != nil && f.Adoption.Refusal() == ""
	}
	return false
}

// red: the newest head's checks failed.
func (p PRFact) red() bool {
	return p.open() && p.HeadFresh && (p.ChecksRollup == "FAILURE" || p.ChecksRollup == "ERROR")
}

func (p PRFact) open() bool { return p.State == "open" || p.State == "draft" }

func (f Facts) anyPR(pred func(PRFact) bool) bool {
	for _, p := range f.PRs {
		if pred(p) {
			return true
		}
	}
	return false
}

// EdgePollInterval is how often a watched step re-reads its facts: PR and
// children facts change in other tables, so the watch polls between deadlines.
const EdgePollInterval = time.Minute

// Why the engine moves an issue.
const (
	ReasonEdge           = "edge"
	ReasonTimeout        = "timeout"
	ReasonClosedUnmerged = "closed_unmerged"
)

// Decision is what the engine does for an issue sitting on a step. Guard is
// the guard of the edge that decided it.
type Decision struct {
	To, Reason, Guard string
}

// FactEdges returns the edges the engine watches: those whose guard reads
// stored facts. Agent guards are decided by the agent's own status write.
func FactEdges(edges []Edge) []Edge {
	var out []Edge
	for _, e := range edges {
		if g, err := ParseGuard(e.Guard); err == nil && g.readsFacts() {
			out = append(out, e)
		}
	}
	return out
}

// HasFactEdges reports whether any edge reads stored facts.
func HasFactEdges(edges []Edge) bool {
	return len(FactEdges(edges)) > 0
}

// Decide checks a step's edges against the stored facts for an issue that
// entered the step at entered. It moves the issue to the first edge, in list
// order, whose guard holds; else to blocked when a closed PR would otherwise
// strand an issue whose edges never mention it; else to the on_timeout of the
// edge with the earliest deadline that has passed (ties by list order).
//
// When nothing moves, nextCheck is when to look again: the earliest future
// deadline, at most EdgePollInterval away. It is zero when no edge reads facts.
func Decide(edges []Edge, f Facts, entered, now time.Time, hasBlocked bool) (d Decision, move bool, nextCheck time.Time) {
	watched := FactEdges(edges)
	if len(watched) == 0 {
		return Decision{}, false, time.Time{}
	}
	if e, ok := FirstMatch(watched, f); ok {
		return Decision{To: e.To, Reason: ReasonEdge, Guard: e.Guard}, true, time.Time{}
	}
	// A PR closed without merging would strand an issue whose edges only wait
	// for a merge or green checks, so it parks the issue unless an edge of
	// the step already names that case.
	if hasBlocked && hasPREdge(watched) && !hasGuard(watched, GuardPRClosedUnmerged) && f.holds(Guard{Kind: GuardPRClosedUnmerged}) {
		return Decision{To: issuestatus.Blocked, Reason: ReasonClosedUnmerged, Guard: GuardPRClosedUnmerged}, true, time.Time{}
	}
	var first *Edge
	var firstAt time.Time
	nextCheck = now.Add(EdgePollInterval)
	for i, e := range watched {
		timeout, err := time.ParseDuration(e.Timeout)
		if err != nil || timeout <= 0 {
			continue
		}
		deadline := entered.Add(timeout)
		if deadline.After(now) {
			if deadline.Before(nextCheck) {
				nextCheck = deadline
			}
			continue
		}
		if first == nil || deadline.Before(firstAt) {
			first, firstAt = &watched[i], deadline
		}
	}
	if first != nil {
		to := first.OnTimeout
		if to == "" && hasBlocked {
			to = issuestatus.Blocked
		}
		if to != "" {
			return Decision{To: to, Reason: ReasonTimeout, Guard: first.Guard}, true, time.Time{}
		}
	}
	return Decision{}, false, nextCheck
}

func hasPREdge(edges []Edge) bool {
	for _, e := range edges {
		if g, err := ParseGuard(e.Guard); err == nil && g.needsTimeout() {
			return true
		}
	}
	return false
}

func hasGuard(edges []Edge, kind string) bool {
	for _, e := range edges {
		if g, err := ParseGuard(e.Guard); err == nil && g.Kind == kind {
			return true
		}
	}
	return false
}

// HasGuard reports whether any edge of the step uses a guard of this kind.
func (s Step) HasGuard(kind string) bool { return hasGuard(s.Edges, kind) }

// MoveNotAllowedError refuses an agent's status write the current step has no
// exit for. Its message lists the allowed moves because agents read it verbatim.
type MoveNotAllowedError struct {
	From, To string
	Allowed  []string
	// Missing names the guards of the step's exits to To that did not hold, each
	// with what makes it hold (CHE-9259).
	Missing []string
}

func (e *MoveNotAllowedError) Error() string {
	if len(e.Missing) > 0 {
		msg := fmt.Sprintf("status %q is not an allowed move from %q: %s", e.To, e.From, strings.Join(e.Missing, "; or "))
		if len(e.Allowed) > 0 {
			msg += "; the moves that work now: " + strings.Join(e.Allowed, ", ")
		}
		return msg
	}
	if len(e.Allowed) == 0 {
		return fmt.Sprintf("status %q is not an allowed move from %q; this step has no agent exit, the workflow moves the issue", e.To, e.From)
	}
	return fmt.Sprintf("status %q is not an allowed move from %q; use one of: %s",
		e.To, e.From, strings.Join(e.Allowed, ", "))
}

// AgentMoves lists the statuses an agent may move an issue to from a step: the
// targets of its agent_done and agent_verdict exits, in list order.
func (d Definition) AgentMoves(key string) []string {
	var moves []string
	for _, e := range d.EdgesOf(key) {
		g, err := ParseGuard(e.Guard)
		if err != nil || g.readsFacts() || g.agentConditional() || slices.Contains(moves, e.To) {
			continue
		}
		moves = append(moves, e.To)
	}
	return moves
}

// CheckAgentMove refuses an agent's move off a step to a status the step has
// no agent exit for, including every move off a step whose exits all wait on
// facts. A step with no exits at all restricts nothing, and cancelling stays
// open so an agent can still close a duplicate.
func CheckAgentMove(def Definition, from, to string) error {
	if len(def.EdgesOf(from)) == 0 || to == issuestatus.Cancelled {
		return nil
	}
	moves := def.AgentMoves(from)
	if slices.Contains(moves, to) {
		return nil
	}
	return &MoveNotAllowedError{From: from, To: to, Allowed: moves}
}

// VerdictOf names the verdict ("CHANGES" or "PASS") that moving from a step to
// a status delivers, or "" when no agent_verdict exit leads there.
func (d Definition) VerdictOf(from, to string) string {
	for _, e := range d.EdgesOf(from) {
		if g, err := ParseGuard(e.Guard); err == nil && g.Kind == GuardAgentVerdict && e.To == to {
			return g.Args[0]
		}
	}
	return ""
}

// guardHints say what makes a conditional exit hold; an agent reads them in a refusal.
var guardHints = map[string]string{
	GuardHumanDone:   "guard human_done: a member's decision on this issue must have chosen done (a decision card option with option_key done or the typed issue.status.set done)",
	GuardPRAllMerged: "guard pr.all_merged: the issue needs at least one linked PR, every linked PR merged and none open",
}

// CheckAgentMoveFacts is CheckAgentMove with the stored facts: an exit gated by
// human_done or pr.all_merged opens when its guard holds. A refusal names each
// guard of the step's exits to the target that failed, and the moves that work.
func CheckAgentMoveFacts(def Definition, from, to string, f Facts) error {
	if err := CheckAgentMove(def, from, to); err == nil {
		return nil
	}
	var missing []string
	for _, e := range def.EdgesOf(from) {
		g, err := ParseGuard(e.Guard)
		if err != nil || e.To != to || !g.opensAgentExit() {
			continue
		}
		if f.holds(g) {
			return nil
		}
		missing = append(missing, guardHints[g.Kind])
	}
	return &MoveNotAllowedError{From: from, To: to, Allowed: def.AgentMoves(from), Missing: missing}
}

// HasConditionalExit reports whether the step has an exit to a status that a
// stored fact can open for an agent, so the caller knows to load the facts.
func (d Definition) HasConditionalExit(from, to string) bool {
	for _, e := range d.EdgesOf(from) {
		if g, err := ParseGuard(e.Guard); err == nil && e.To == to && g.opensAgentExit() {
			return true
		}
	}
	return false
}
