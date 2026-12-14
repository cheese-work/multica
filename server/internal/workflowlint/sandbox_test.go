package workflowlint

import (
	"fmt"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

func boolp(b bool) *bool { return &b }

// WF016 (CHE-12607): the failing fixture is an antigravity runtime that reports
// daemon_sandbox.isolated=true.
func TestWF016IsolatedSandboxIncompatibleProvider(t *testing.T) {
	antigravity := Agent{Provider: "antigravity", RuntimeID: "r", RuntimeVersion: "1.5.27", RuntimeOnline: true}
	for name, tc := range map[string]struct {
		agent Agent
		want  int
	}{
		"isolated antigravity fails":      {withIsolated(antigravity, boolp(true)), 1},
		"unisolated antigravity passes":   {withIsolated(antigravity, boolp(false)), 0},
		"unreported isolation is skipped": {withIsolated(antigravity, nil), 0},
		"unlisted provider is skipped":    {withIsolated(good, boolp(true)), 0},
		"hidden agent is skipped": {func() Agent {
			a := withIsolated(antigravity, boolp(true))
			a.Hidden = true
			return a
		}(), 0},
	} {
		fs := LintWith(withHandler("in_progress", agentH("a")), Env{Agents: map[string]Agent{"a": tc.agent}})
		if got := countAt(fs, "WF016", "in_progress"); got != tc.want {
			t.Errorf("%s: WF016 findings = %d, want %d (%v)", name, got, tc.want, rules(fs))
		}
	}
	fs := LintWith(withHandler("in_progress", agentH("a")), Env{Agents: map[string]Agent{"a": withIsolated(antigravity, boolp(true))}})
	for _, f := range fs {
		if f.Rule == "WF016" && f.Step == "in_progress" && (f.Level != LevelError || f.Step != "in_progress" || !strings.Contains(f.Hint, "unisolated")) {
			t.Errorf("finding = %+v", f)
		}
	}
	if fs := LintWith(withHandler("in_progress", agentH("a")), Env{}); countRule(fs, "WF016") != 0 {
		t.Error("no Env, no WF016")
	}
}

func countAt(fs []Finding, rule, step string) int {
	n := 0
	for _, f := range fs {
		if f.Rule == rule && f.Step == step {
			n++
		}
	}
	return n
}

func withIsolated(a Agent, v *bool) Agent {
	a.SandboxIsolated = v
	return a
}

func TestWF016MissingSubWorkflow(t *testing.T) {
	def := clean()
	def.Steps[0].SubWorkflow = &issueworkflow.SubWorkflow{WorkflowID: "gone"}
	if fs := LintWith(def, Env{Workflows: map[string]WorkflowRef{"other": {}}}); countRule(fs, "WF016") != 1 {
		t.Errorf("a missing sub-workflow must raise WF016: %v", rules(LintWith(def, Env{Workflows: map[string]WorkflowRef{"other": {}}})))
	}
	if fs := LintWith(def, Env{Workflows: map[string]WorkflowRef{"gone": {}}}); countRule(fs, "WF016") != 0 {
		t.Error("an existing sub-workflow passes")
	}
	if fs := LintWith(def, Env{}); countRule(fs, "WF016") != 0 {
		t.Error("nil Workflows skips the rule")
	}
}

func TestSandboxCompatListIsReviewedData(t *testing.T) {
	if _, ok := sandboxCompatByProvider.isolatedIncompatible("Antigravity"); !ok {
		t.Error("the failing fixture provider must be listed, case-insensitively")
	}
	if _, ok := sandboxCompatByProvider.isolatedIncompatible("codex"); ok {
		t.Error("codex is not listed")
	}
}

func agentSteps(ids ...string) *issueworkflow.Definition {
	def := clean()
	def.Steps = nil
	for i, id := range ids {
		def.Steps = append(def.Steps, issueworkflow.Step{StatusKey: fmt.Sprintf("s%d", i), Handler: issueworkflow.Handler{Type: issueworkflow.HandlerAgent, ID: id}})
	}
	return &def
}

// withExtraStep adds one step with a non-agent handler to def.
func withExtraStep(def *issueworkflow.Definition, typ string) *issueworkflow.Definition {
	def.Steps = append(def.Steps, issueworkflow.Step{StatusKey: "extra", Handler: issueworkflow.Handler{Type: typ}})
	return def
}

func TestRefOfReadsRetiredAndPaused(t *testing.T) {
	agents := map[string]Agent{
		"live": {}, "gone": {Archived: true}, "gone2": {Archived: true}, "pause": {Paused: true}, "hid": {Archived: true, Hidden: true},
	}
	for name, tc := range map[string]struct {
		def  *issueworkflow.Definition
		want WorkflowRef
	}{
		"steps do not decode":        {nil, WorkflowRef{Retired: true}},
		"every agent archived":       {agentSteps("gone", "gone2"), WorkflowRef{Retired: true}},
		"every agent paused":         {agentSteps("pause"), WorkflowRef{Paused: true}},
		"paused and archived":        {agentSteps("pause", "gone"), WorkflowRef{Paused: true}},
		"one live agent":             {agentSteps("live", "gone"), WorkflowRef{}},
		"a hidden agent counts live": {agentSteps("hid"), WorkflowRef{}},
		"an unloaded agent is live":  {agentSteps("unknown"), WorkflowRef{}},
		"no agent handler":           {agentSteps(), WorkflowRef{}},
		"archived agent and author":  {withExtraStep(agentSteps("gone"), issueworkflow.HandlerAuthor), WorkflowRef{}},
		"paused agent and reviewer":  {withExtraStep(agentSteps("pause"), issueworkflow.HandlerReviewer), WorkflowRef{}},
		"archived agent and member":  {withExtraStep(agentSteps("gone"), issueworkflow.HandlerMember), WorkflowRef{}},
		"archived agent, none step":  {withExtraStep(agentSteps("gone"), issueworkflow.HandlerNone), WorkflowRef{Retired: true}},
	} {
		if got := RefOf(tc.def, agents); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestWF016RetiredAndPausedSubWorkflow(t *testing.T) {
	def := clean()
	def.Steps[0].SubWorkflow = &issueworkflow.SubWorkflow{WorkflowID: "child"}
	for name, tc := range map[string]struct {
		ref   WorkflowRef
		level Level
		count int
	}{
		"retired": {WorkflowRef{Retired: true}, LevelError, 1},
		"paused":  {WorkflowRef{Paused: true}, LevelWarning, 1},
		"live":    {WorkflowRef{}, "", 0},
	} {
		fs := LintWith(def, Env{Workflows: map[string]WorkflowRef{"child": tc.ref}})
		if countRule(fs, "WF016") != tc.count {
			t.Errorf("%s: WF016 findings = %d, want %d: %v", name, countRule(fs, "WF016"), tc.count, rules(fs))
		}
		for _, f := range fs {
			if f.Rule == "WF016" && f.Level != tc.level {
				t.Errorf("%s: level = %s, want %s", name, f.Level, tc.level)
			}
		}
	}
}
