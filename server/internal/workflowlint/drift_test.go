package workflowlint

import (
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

func ruleCount(fs []Finding, rule string) int {
	n := 0
	for _, f := range fs {
		if f.Rule == rule {
			n++
		}
	}
	return n
}

// CHE-12670 (a): an agent that is a capability_routing author and also a
// routing override target is the shape that poisoned the Router set.
func TestLintDrift_AuthorAlsoOverrideTarget(t *testing.T) {
	fs := LintDrift(DriftInput{
		Authors:   map[string][]string{"eng": {"chore", "feat"}},
		Overrides: map[string]string{"wf-unused:need_decision": "eng", "todo": "other"},
	})
	if ruleCount(fs, "WFD01") != 1 {
		t.Fatalf("findings = %+v, want exactly one WFD01", fs)
	}
	f := fs[0]
	for _, want := range []string{"eng", "capability_routing.chore.author", `overrides["wf-unused:need_decision"]`} {
		if !strings.Contains(f.Message, want) {
			t.Errorf("message %q does not name %q", f.Message, want)
		}
	}
	if f.Level != LevelWarning {
		t.Errorf("level = %s, want warning", f.Level)
	}
}

func TestLintDrift_NoOverlapNoFinding(t *testing.T) {
	fs := LintDrift(DriftInput{Authors: map[string][]string{"eng": {"feat"}}, Overrides: map[string]string{"todo": "router2"}})
	if len(fs) != 0 {
		t.Fatalf("findings = %+v, want none", fs)
	}
}

func stepWith(status, agent string) issueworkflow.Step {
	return issueworkflow.Step{StatusKey: status, Handler: issueworkflow.Handler{Type: issueworkflow.HandlerAgent, ID: agent}}
}

// (b): an active workflow whose step names a retired agent or no agent at all.
func TestLintDrift_ActiveWorkflowRetiredOrUnsetAgent(t *testing.T) {
	in := DriftInput{
		Agents: map[string]Agent{"live": {}, "old": {Archived: true}},
		Workflows: []DriftWorkflow{
			{ID: "w1", Name: "Active", Active: true, Def: issueworkflow.Definition{Steps: []issueworkflow.Step{
				stepWith("todo", "live"), stepWith("in_progress", "old"), stepWith("blocked", ""), stepWith("done", "gone"),
			}}},
			{ID: "w2", Name: "Unused", Active: false, Def: issueworkflow.Definition{Steps: []issueworkflow.Step{stepWith("todo", "old")}}},
		},
	}
	fs := LintDrift(in)
	if got := ruleCount(fs, "WFD02"); got != 3 {
		t.Fatalf("WFD02 findings = %d (%+v), want 3: archived, unset, missing; the unused workflow is skipped", got, fs)
	}
	for _, f := range fs {
		if f.Workflow != "Active" {
			t.Errorf("finding %+v is for a workflow that is not active", f)
		}
	}
}

// (b): a step preset the handler agent does not have is an unset preset.
func TestLintDrift_UnsetStepPreset(t *testing.T) {
	withPreset := func(status, agent, preset string) issueworkflow.Step {
		s := stepWith(status, agent)
		s.Handler.Preset = preset
		return s
	}
	in := DriftInput{
		Agents:  map[string]Agent{"live": {}},
		Presets: map[string]map[string]bool{"live": {"fast": true}},
		Workflows: []DriftWorkflow{
			{ID: "w1", Name: "Active", Active: true, Def: issueworkflow.Definition{Steps: []issueworkflow.Step{
				withPreset("todo", "live", "fast"), withPreset("in_progress", "live", "deep"), withPreset("blocked", "live", "base"), withPreset("done", "live", ""),
			}}},
			{ID: "w2", Name: "Unused", Active: false, Def: issueworkflow.Definition{Steps: []issueworkflow.Step{withPreset("todo", "live", "deep")}}},
		},
	}
	fs := LintDrift(in)
	if len(fs) != 1 || fs[0].Rule != "WFD02" || fs[0].Step != "in_progress" || !strings.Contains(fs[0].Message, `"deep"`) {
		t.Fatalf("findings = %+v, want one WFD02 for preset deep on in_progress", fs)
	}
	in.Presets = nil
	if fs := LintDrift(in); len(fs) != 0 {
		t.Fatalf("nil Presets must skip the check, got %+v", fs)
	}
}

func TestLintDrift_HiddenAgentIsNotJudged(t *testing.T) {
	fs := LintDrift(DriftInput{
		Agents:    map[string]Agent{"h": {Hidden: true, Archived: true}},
		Workflows: []DriftWorkflow{{Name: "W", Active: true, Def: issueworkflow.Definition{Steps: []issueworkflow.Step{stepWith("todo", "h")}}}},
	})
	if len(fs) != 0 {
		t.Fatalf("findings = %+v: a hidden agent must not be disclosed", fs)
	}
}

// (c): todo issues sitting in a paused project.
func TestLintDrift_TodoIssuesInPausedProject(t *testing.T) {
	fs := LintDrift(DriftInput{PausedProjects: []DriftProject{{ID: "p1", Name: "Paused", TodoIssues: 4}, {ID: "p2", Name: "Empty", TodoIssues: 0}}})
	if ruleCount(fs, "WFD03") != 1 || !strings.Contains(fs[0].Message, "Paused") || !strings.Contains(fs[0].Message, "4") {
		t.Fatalf("findings = %+v, want one WFD03 naming the project and 4 issues", fs)
	}
}
