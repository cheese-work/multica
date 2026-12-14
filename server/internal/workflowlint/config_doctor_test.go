package workflowlint

import (
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

func withPreset(key, id, preset string) issueworkflow.Definition {
	h := agentH(id)
	h.Preset = preset
	return withHandler(key, h)
}

// WF017: a step preset the handler agent does not have.
func TestWF017PresetNotOnTheHandlerAgent(t *testing.T) {
	for name, tc := range map[string]struct {
		preset  string
		presets []string
		want    int
	}{
		"missing preset warns":       {"deep", []string{"fast"}, 1},
		"present preset passes":      {"deep", []string{"deep"}, 0},
		"agent has none warns":       {"deep", []string{}, 1},
		"presets not loaded skip":    {"deep", nil, 0},
		"base always resolves":       {"base", []string{}, 0},
		"no preset on the step":      {"", []string{}, 0},
		"preset name is exact match": {"Deep", []string{"deep"}, 1},
	} {
		a := good
		a.Presets = tc.presets
		fs := LintWith(withPreset("in_progress", "a", tc.preset), Env{Agents: map[string]Agent{"a": a}})
		if got := countAt(fs, "WF017", "in_progress"); got != tc.want {
			t.Errorf("%s: WF017 findings = %d, want %d (%v)", name, got, tc.want, rules(fs))
		}
	}
	hidden := good
	hidden.Hidden, hidden.Presets = true, []string{}
	if fs := LintWith(withPreset("in_progress", "a", "deep"), Env{Agents: map[string]Agent{"a": hidden}}); countRule(fs, "WF017") != 0 {
		t.Error("a hidden agent is skipped")
	}
	if fs := LintWith(withPreset("in_progress", "a", "deep"), Env{}); countRule(fs, "WF017") != 0 {
		t.Error("no Env, no WF017")
	}
}

// WF018: an agent that is both a capability_routing author and a Router.
func TestWF018RouterAuthorOverlap(t *testing.T) {
	author := issueworkflow.Handler{Type: issueworkflow.HandlerAuthor}
	def := withHandler("in_progress", author)
	env := Env{
		AuthorAgents: map[string][]string{"a1": {"default", "feat"}, "a2": {"bug"}},
		RouterAgents: map[string]string{"a1": "overrides.merged", "r": "primary"},
	}
	fs := LintWith(def, env)
	if got := countRule(fs, "WF018"); got != 1 {
		t.Fatalf("WF018 findings = %d, want 1 (%v)", got, rules(fs))
	}
	for _, f := range fs {
		if f.Rule == "WF018" && (f.Level != LevelWarning || !strings.Contains(f.Message, "a1") || !strings.Contains(f.Message, "overrides.merged") || f.Step != "in_progress") {
			t.Errorf("finding = %+v", f)
		}
	}
	env.RouterAgents = map[string]string{"r": "primary"}
	if fs := LintWith(def, env); countRule(fs, "WF018") != 0 {
		t.Error("disjoint author and router sets must pass")
	}
	if fs := LintWith(withHandler("in_progress", agentH("a1")), Env{AuthorAgents: env.AuthorAgents, RouterAgents: map[string]string{"a1": "primary"}}); countRule(fs, "WF018") != 0 {
		t.Error("a workflow with no author step is not asked")
	}
	if fs := LintWith(def, Env{AuthorAgents: env.AuthorAgents}); countRule(fs, "WF018") != 0 {
		t.Error("no router facts, no WF018")
	}
}
