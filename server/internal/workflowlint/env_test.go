package workflowlint

import (
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

func agentH(id string) issueworkflow.Handler {
	return issueworkflow.Handler{Type: issueworkflow.HandlerAgent, ID: id}
}

// good is a healthy agent on the one recorded qualified runtime (CHE-2574).
var good = Agent{Provider: "codex", RuntimeID: x99Codex, RuntimeVersion: "0.166.0", RuntimeOnline: true}

// withHandler returns clean() with the handler of step key replaced.
func withHandler(key string, h issueworkflow.Handler) issueworkflow.Definition {
	def := clean()
	for i := range def.Steps {
		if def.Steps[i].StatusKey == key {
			def.Steps[i].Handler = h
		}
	}
	return def
}

func TestCleanWorkflowWithEnvHasNoFindings(t *testing.T) {
	env := Env{Agents: map[string]Agent{"a": good}, Live: true, Usage: &Usage{Projects: 1}}
	if fs := LintWith(clean(), env); len(fs) != 0 {
		t.Fatalf("want no findings, got %v", rules(fs))
	}
}

func TestWF004UnusableAgent(t *testing.T) {
	cases := map[string]map[string]Agent{
		"archived": {"a": {Provider: "claude", RuntimeOnline: true, Archived: true}},
		"paused":   {"a": {Provider: "claude", RuntimeOnline: true, Paused: true}},
		"deleted":  {},
	}
	for name, agents := range cases {
		t.Run(name, func(t *testing.T) {
			fs := LintWith(clean(), Env{Agents: agents})
			if !has(fs, "WF004", "todo") {
				t.Fatalf("want WF004@todo, got %v", rules(fs))
			}
			for _, f := range fs {
				if f.Rule == "WF004" && f.Level != LevelError {
					t.Fatalf("WF004 must be an error, got %s", f.Level)
				}
			}
		})
	}
	if fs := LintWith(clean(), Env{Agents: map[string]Agent{"a": good}}); countRule(fs, "WF004") != 0 {
		t.Fatalf("healthy agent: want no WF004, got %v", rules(fs))
	}
	if fs := LintWith(clean(), Env{}); countRule(fs, "WF004") != 0 {
		t.Fatalf("no agent data: want no WF004, got %v", rules(fs))
	}
}

func TestWF005RuntimeNotQualified(t *testing.T) {
	codex := func(version string) Env {
		return Env{Agents: map[string]Agent{"a": {Provider: "codex", RuntimeID: x99Codex, RuntimeVersion: version, RuntimeOnline: true}}}
	}
	// 0.155.1 (CHE-735) was replaced by 0.166.0 (CHE-2574): X99 no longer reports it.
	if fs := LintWith(clean(), codex("0.155.1")); !has(fs, "WF005", "todo") {
		t.Fatalf("codex 0.155.1: want WF005@todo, got %v", rules(fs))
	}
	if fs := LintWith(clean(), codex("")); !has(fs, "WF005", "todo") {
		t.Fatalf("codex, unknown version: want WF005, got %v", rules(fs))
	}
	for _, v := range []string{"0.166.0", "codex-cli 0.166.0"} {
		if fs := LintWith(clean(), codex(v)); countRule(fs, "WF005") != 0 {
			t.Fatalf("codex %q is qualified, got %v", v, rules(fs))
		}
	}
	// Claude Code is qualified only as 2.1.318 on the X99 Claude runtime (CHE-6366).
	claude := func(version string) Env {
		return Env{Agents: map[string]Agent{"a": {Provider: "claude", RuntimeID: x99Claude, RuntimeVersion: version, RuntimeOnline: true}}}
	}
	for _, v := range []string{"2.1.318", "2.1.318 (Claude Code)"} {
		if fs := LintWith(clean(), claude(v)); countRule(fs, "WF005") != 0 {
			t.Fatalf("claude %q on X99: want no WF005, got %v", v, rules(fs))
		}
	}
	for _, v := range []string{"2.1.307", "2.1.0", ""} {
		if fs := LintWith(clean(), claude(v)); !has(fs, "WF005", "todo") {
			t.Fatalf("claude %q is not qualified: want WF005, got %v", v, rules(fs))
		}
	}
	other := Env{Agents: map[string]Agent{"a": {Provider: "claude", RuntimeID: "cdd16bd4-f33a-4065-929a-984d1b921b96", RuntimeVersion: "2.1.318", RuntimeOnline: true}}}
	if fs := LintWith(clean(), other); !has(fs, "WF005", "todo") {
		t.Fatalf("claude 2.1.318 on another runtime: want WF005, got %v", rules(fs))
	}
}

const x99Claude = "cc2a0ee7-9d1f-41b1-a50f-88390b8aadc9"

const x99Codex = "bc0835c7-a25d-4a16-a3bc-e2921d092ed9"

const e5Claude = "f9bf31fd-157a-4bd9-87ce-14b4a1a75005"

const e5Codex = "776f640b-8822-48d8-9122-df3e8d3548ad"

// CHE-10663 (decision card, 28 Nov 2026): the e5 runtimes are write-qualified
// on exactly these versions and nowhere else.
func TestWF005QualifiesE5Runtimes(t *testing.T) {
	at := func(provider, rt, version string) Env {
		return Env{Agents: map[string]Agent{"a": {Provider: provider, RuntimeID: rt, RuntimeVersion: version, RuntimeOnline: true}}}
	}
	for name, env := range map[string]Env{
		"e5 claude 2.1.332": at("claude", e5Claude, "2.1.332 (Claude Code)"),
		"e5 codex 0.172.0":  at("codex", e5Codex, "codex-cli 0.172.0"),
	} {
		if fs := LintWith(clean(), env); countRule(fs, "WF005") != 0 {
			t.Fatalf("%s: want no WF005, got %v", name, rules(fs))
		}
	}
	for name, env := range map[string]Env{
		"e5 claude other version":  at("claude", e5Claude, "2.1.333 (Claude Code)"),
		"e5 codex other version":   at("codex", e5Codex, "codex-cli 0.172.1"),
		"claude 2.1.332 elsewhere": at("claude", x99Claude, "2.1.332 (Claude Code)"),
		"codex 0.172.0 elsewhere":  at("codex", x99Codex, "codex-cli 0.172.0"),
	} {
		if fs := LintWith(clean(), env); !has(fs, "WF005", "todo") {
			t.Fatalf("%s: want WF005, got %v", name, rules(fs))
		}
	}
}

func TestWF005QualifiesAntigravityRuntime(t *testing.T) {
	at := func(rt, version string) Env {
		return Env{Agents: map[string]Agent{"a": {Provider: "antigravity", RuntimeID: rt, RuntimeVersion: version, RuntimeOnline: true}}}
	}
	if fs := LintWith(clean(), at(x99Antigravity, "1.5.27")); countRule(fs, "WF005") != 0 {
		t.Fatalf("antigravity 1.5.27: want no WF005, got %v", rules(fs))
	}
	// CHE-12194: a client auto-update inside the qualified minor (1.5.x) stays qualified.
	for _, v := range []string{"1.5.28", "1.5.99", "Antigravity 1.5.30"} {
		if fs := LintWith(clean(), at(x99Antigravity, v)); countRule(fs, "WF005") != 0 {
			t.Fatalf("antigravity %q: want no WF005, got %v", v, rules(fs))
		}
	}
	for name, env := range map[string]Env{
		"antigravity retired 1.5.25": at(x99Antigravity, "1.5.25"),
		"antigravity retired 1.5.26": at(x99Antigravity, "1.5.26"),
		"antigravity next minor":     at(x99Antigravity, "1.6.0"),
		"antigravity next major":     at(x99Antigravity, "2.0.0"),
		"antigravity unreported":     at(x99Antigravity, ""),
		"other antigravity runtime":  at("another-runtime", "1.5.27"),
	} {
		if fs := LintWith(clean(), env); !has(fs, "WF005", "todo") {
			t.Fatalf("%s: want WF005, got %v", name, rules(fs))
		}
	}
}

const x99Antigravity = "ad21b263-a072-4a93-a336-60b789180a0e"

func TestWF005SeedBindsCodexToX99(t *testing.T) {
	at := func(rt string) Env {
		return Env{Agents: map[string]Agent{"a": {Provider: "codex", RuntimeID: rt, RuntimeVersion: "0.166.0", RuntimeOnline: true}}}
	}
	if fs := LintWith(clean(), at(x99Codex)); countRule(fs, "WF005") != 0 {
		t.Fatalf("X99 codex 0.166.0: want no WF005, got %v", rules(fs))
	}
	for name, rt := range map[string]string{"C00": "a596f781-3a60-414c-b346-ebc11d72451c", "missing": ""} {
		if fs := LintWith(clean(), at(rt)); !has(fs, "WF005", "todo") {
			t.Fatalf("codex 0.166.0 on %s runtime: want WF005, got %v", name, rules(fs))
		}
	}
}

func TestWF005FailsClosed(t *testing.T) {
	for _, provider := range []string{"typo-provider", ""} {
		env := Env{Agents: map[string]Agent{"a": {Provider: provider, RuntimeVersion: "1.0.0", RuntimeOnline: true}}}
		if fs := LintWith(clean(), env); !has(fs, "WF005", "todo") {
			t.Fatalf("provider %q is not listed: want WF005, got %v", provider, rules(fs))
		}
	}
	q := qualifiedRuntimes{"empty": {}}
	if q.qualifies(Agent{Provider: "empty", RuntimeVersion: "1.0.0"}) {
		t.Fatal("an empty list qualifies nothing")
	}
	// "*" is not a wildcard: a version that was never qualified never passes.
	q = qualifiedRuntimes{"any": {{Version: "*"}}}
	if q.qualifies(Agent{Provider: "any", RuntimeVersion: "9.9"}) || q.qualifies(Agent{Provider: "any"}) {
		t.Fatal(`version "*" must not qualify an unlisted version`)
	}
}

// CHE-12194: a qualified version is exact unless the entry is written as a
// minor wildcard ("1.5.x") or a bounded range (">=1.5.27 <1.6.0").
func TestQualifiedVersionPatterns(t *testing.T) {
	cases := []struct {
		pattern, reported string
		want              bool
	}{
		{"1.5.27", "1.5.27", true},
		{"1.5.27", "1.5.28", false}, // a bare version is an exact pin
		{"1.5.27", "1.5.26", false},
		{"1.5.x", "1.5.27", true},
		{"1.5.x", "1.5.28", true},
		{"1.5.x", "1.5.0", true},
		{"1.5.x", "1.6.0", false},
		{"1.5.x", "2.5.1", false},
		{"1.5.x", "1.50.1", false}, // components, not string prefixes
		{"1.5.x", "1.5", false},
		{"1.x", "1.9.3", true},
		{"1.x", "2.0.0", false},
		{">=1.5.27 <1.6.0", "1.5.27", true},
		{">=1.5.27 <1.6.0", "1.5.28", true},
		{">=1.5.27 <1.6.0", "1.5.100", true},
		{">=1.5.27 <1.6.0", "1.5.26", false},
		{">=1.5.27 <1.6.0", "1.6.0", false},
		{">=1.5.27 <1.6.0", "2.0.0", false},
		{">=1.5.27 <1.6.0", "1.5", false},
		{">=1.5.27 <1.6.0", "", false},
		{">=1.5.27", "9.0.0", false}, // a range needs an upper bound
		{"<1.6.0", "1.5.1", false},   // and a lower bound
		{">=1.5.27 <1.6.0 x", "1.5.28", false},
		{">=a.b <1.6.0", "1.5.28", false}, // malformed fails closed
		{"1.5.x.x", "1.5.1", false},
		{"x", "1.5.1", false},
		{"*", "1.5.1", false},
	}
	for _, c := range cases {
		q := qualifiedRuntimes{"p": {{Version: c.pattern}}}
		if got := q.qualifies(Agent{Provider: "p", RuntimeVersion: c.reported}); got != c.want {
			t.Errorf("pattern %q, reported %q: want %v, got %v", c.pattern, c.reported, c.want, got)
		}
	}
	// A range still honours the runtime binding.
	q := qualifiedRuntimes{"p": {{Version: "1.5.x", RuntimeID: "rt-a"}}}
	if q.qualifies(Agent{Provider: "p", RuntimeVersion: "1.5.28", RuntimeID: "rt-b"}) {
		t.Fatal("a minor wildcard must not widen the runtime binding")
	}
}

func TestQualifiedRuntimeID(t *testing.T) {
	q := qualifiedRuntimes{"codex": {{Version: "0.155.1", RuntimeID: "x99"}}}
	if !q.qualifies(Agent{Provider: "codex", RuntimeVersion: "0.155.1", RuntimeID: "x99"}) {
		t.Fatal("matching runtime id and version must qualify")
	}
	if q.qualifies(Agent{Provider: "codex", RuntimeVersion: "0.155.1", RuntimeID: "c00"}) {
		t.Fatal("another runtime must not qualify")
	}
}

// authorReviewer is clean() with an agent_review step handled by "r".
func authorReviewer() issueworkflow.Definition {
	def := withHandler("in_progress", agentH("a"))
	def.Steps = append(def.Steps[:3], append([]step{{StatusKey: "agent_review", Handler: agentH("r"),
		Edges: []edge{{To: "in_review", Guard: "agent_verdict(PASS)"}, {To: "in_progress", Guard: "agent_verdict(CHANGES)"}}}}, def.Steps[3:]...)...)
	def.Steps[2].Edges[0].To = "agent_review"
	return def
}

func TestWF006SameLab(t *testing.T) {
	claude := Agent{Provider: "claude", RuntimeOnline: true}
	codex := Agent{Provider: "codex", RuntimeVersion: "0.166.0", RuntimeOnline: true}
	same := Env{Agents: map[string]Agent{"a": claude, "r": claude}}
	fs := LintWith(authorReviewer(), same)
	if !has(fs, "WF006", "agent_review") {
		t.Fatalf("same lab: want WF006@agent_review, got %v", rules(fs))
	}
	for _, f := range fs {
		if f.Rule == "WF006" && f.Level != LevelError {
			t.Fatalf("WF006 must be an error, got %s", f.Level)
		}
	}
	// A Claude author with a Codex reviewer is cross-lab.
	cross := Env{Agents: map[string]Agent{"a": claude, "r": codex}}
	if fs := LintWith(authorReviewer(), cross); countRule(fs, "WF006") != 0 {
		t.Fatalf("cross-lab: want no WF006, got %v", rules(fs))
	}
	// Model beats provider: an opencode agent on a Claude model is Anthropic.
	oc := Agent{Provider: "opencode", Model: "claude-sonnet-5-5", RuntimeOnline: true}
	if fs := LintWith(authorReviewer(), Env{Agents: map[string]Agent{"a": claude, "r": oc}}); !has(fs, "WF006", "agent_review") {
		t.Fatalf("model maps to Anthropic: want WF006, got %v", rules(fs))
	}
}

func TestWF006UnknownLabWarns(t *testing.T) {
	mystery := Agent{Provider: "mystery", RuntimeOnline: true}
	fs := LintWith(authorReviewer(), Env{Agents: map[string]Agent{"a": good, "r": mystery}})
	for _, f := range fs {
		if f.Rule == "WF006" {
			if f.Level != LevelWarning || !strings.Contains(f.Message, "lab unknown") {
				t.Fatalf("want warning containing 'lab unknown', got %+v", f)
			}
			return
		}
	}
	t.Fatalf("unknown lab must warn, got %v", rules(fs))
}

func TestWF006OutOfScope(t *testing.T) {
	claude := Agent{Provider: "claude", RuntimeOnline: true}
	env := Env{Agents: map[string]Agent{"a": claude, "r": claude}}
	t.Run("no agent_review (Gate and Report shapes)", func(t *testing.T) {
		def := withHandler("in_progress", agentH("a"))
		if fs := LintWith(def, env); countRule(fs, "WF006") != 0 {
			t.Fatalf("want no WF006, got %v", rules(fs))
		}
	})
	t.Run("agent_review handler is not concrete", func(t *testing.T) {
		def := authorReviewer()
		def.Steps[3].Handler = issueworkflow.Handler{Type: issueworkflow.HandlerHumanByRole}
		if fs := LintWith(def, env); countRule(fs, "WF006") != 0 {
			t.Fatalf("want no WF006, got %v", rules(fs))
		}
	})
	t.Run("in_progress is dynamic", func(t *testing.T) {
		def := authorReviewer()
		def.Steps[2].Handler = none
		def.Steps[2].DynamicAssignment = true
		if fs := LintWith(def, env); countRule(fs, "WF006") != 0 {
			t.Fatalf("want no WF006, got %v", rules(fs))
		}
	})
}

func TestWF012RuntimeOffline(t *testing.T) {
	off := Env{Agents: map[string]Agent{"a": {Provider: "claude", RuntimeOnline: false}}}
	if fs := LintWith(clean(), off); countRule(fs, "WF012") != 0 {
		t.Fatalf("save time (Live=false): want no WF012, got %v", rules(fs))
	}
	off.Live = true
	fs := LintWith(clean(), off)
	if !has(fs, "WF012", "todo") {
		t.Fatalf("live: want WF012@todo, got %v", rules(fs))
	}
	for _, f := range fs {
		if f.Rule == "WF012" && f.Level != LevelWarning {
			t.Fatalf("WF012 must be a warning, got %s", f.Level)
		}
	}
	on := Env{Agents: map[string]Agent{"a": good}, Live: true}
	if fs := LintWith(clean(), on); countRule(fs, "WF012") != 0 {
		t.Fatalf("online: want no WF012, got %v", rules(fs))
	}
}

func TestWF013Unused(t *testing.T) {
	fs := LintWith(clean(), Env{Usage: &Usage{}})
	if !has(fs, "WF013", "") {
		t.Fatalf("unused: want WF013, got %v", rules(fs))
	}
	for _, f := range fs {
		if f.Rule == "WF013" && f.Level != LevelInfo {
			t.Fatalf("WF013 must be info, got %s", f.Level)
		}
	}
	for name, u := range map[string]Usage{"project": {Projects: 1}, "referenced": {ReferencedByWorkflow: true}} {
		if fs := LintWith(clean(), Env{Usage: &u}); countRule(fs, "WF013") != 0 {
			t.Fatalf("%s: want no WF013, got %v", name, rules(fs))
		}
	}
	def := clean()
	def.IsDefault = true
	if fs := LintWith(def, Env{Usage: &Usage{}}); countRule(fs, "WF013") != 0 {
		t.Fatalf("default workflow: want no WF013, got %v", rules(fs))
	}
	if fs := LintWith(clean(), Env{}); countRule(fs, "WF013") != 0 {
		t.Fatalf("no usage data: want no WF013, got %v", rules(fs))
	}
}

func TestEmbeddedConfigsParse(t *testing.T) {
	if len(qualified) != 3 || len(qualified["claude"]) != 2 || len(qualified["codex"]) != 2 || qualified["codex"][0].Version != "0.166.0" || len(qualified["antigravity"]) != 1 || qualified["antigravity"][0].Version != ">=1.5.27 <1.6.0" || qualified["antigravity"][0].RuntimeID != x99Antigravity {
		t.Fatalf("seed: want codex 0.166.0 and antigravity >=1.5.27 <1.6.0, got %v", qualified)
	}
	if lab, ok := labs.of(Agent{Provider: "codex"}); !ok || lab != "OpenAI" {
		t.Fatalf("codex lab: got %q %v", lab, ok)
	}
}

// A hidden agent is one the caller may not see. No finding may disclose its
// provider, runtime version, state or lab.
func TestHiddenAgentLeaksNothing(t *testing.T) {
	hidden := Agent{Provider: "codex", RuntimeVersion: "0.1.0", Archived: true, Paused: true, Hidden: true}
	def := clean()
	for i := range def.Steps {
		if def.Steps[i].StatusKey == "in_progress" || def.Steps[i].StatusKey == "agent_review" {
			def.Steps[i].Handler = agentH("a")
		}
	}
	fs := LintWith(def, Env{Agents: map[string]Agent{"a": hidden}, Live: true})
	for _, f := range fs {
		switch f.Rule {
		case "WF004", "WF005", "WF006", "WF012":
			t.Fatalf("hidden agent produced %s: %s", f.Rule, f.Message)
		}
		if strings.Contains(f.Message, "codex") || strings.Contains(f.Message, "0.1.0") {
			t.Fatalf("finding leaks agent detail: %s", f.Message)
		}
	}
}
