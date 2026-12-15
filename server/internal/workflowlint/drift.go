package workflowlint

import (
	"fmt"
	"sort"

	"github.com/multica-ai/multica/server/internal/agentpreset"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

// Config drift doctor (CHE-12670): workspace-level checks across settings,
// workflows and projects that no single workflow's Lint can see. Pure: the
// caller loads the state. Rules WFD01-WFD03.

// DriftWorkflow is one workflow with whether it is in use.
type DriftWorkflow struct {
	ID     string
	Name   string
	Active bool // a project runs it, or it is the Default workflow
	Def    issueworkflow.Definition
}

// DriftProject is a paused project and how many todo issues it holds.
type DriftProject struct {
	ID         string
	Name       string
	TodoIssues int
}

// DriftInput is the state the drift rules read. A nil Agents skips WFD02.
type DriftInput struct {
	// Authors maps an agent id to the issue types whose capability_routing
	// author it is.
	Authors map[string][]string
	// Overrides is background_agents.routing.overrides: key to agent id.
	Overrides map[string]string
	// Agents is the agent view WFD02 judges; an id missing from a non-nil map
	// is a deleted agent.
	Agents map[string]Agent
	// Presets maps an agent id to the names of its presets. A step preset that
	// is not in the handler agent's set is unset. Nil skips the preset check.
	Presets        map[string]map[string]bool
	Workflows      []DriftWorkflow
	PausedProjects []DriftProject
}

// LintDrift returns the drift findings, in a stable order.
func LintDrift(in DriftInput) []Finding {
	var out []Finding
	add := func(rule string, level Level, workflow, step, msg, hint string) {
		out = append(out, Finding{Rule: rule, Level: level, Workflow: workflow, Step: step, Message: msg, Hint: hint})
	}

	// WFD01: an author named by an override is the CHE-12670 poisoning shape.
	keys := make([]string, 0, len(in.Overrides))
	for k := range in.Overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		agent := in.Overrides[key]
		types := in.Authors[agent]
		if len(types) == 0 {
			continue
		}
		sorted := append([]string(nil), types...)
		sort.Strings(sorted)
		add("WFD01", LevelWarning, "", "",
			fmt.Sprintf("Agent %s is both capability_routing.%s.author and background_agents.routing.overrides[%q].", agent, sorted[0], key),
			"Remove the override or pick another author; an override agent can be treated as a Router, which cannot implement.")
	}

	// WFD02: an active workflow that hands a step to a retired or unset agent.
	if in.Agents != nil {
		for _, wf := range in.Workflows {
			if !wf.Active {
				continue
			}
			for _, s := range wf.Def.Steps {
				if s.Handler.Type != issueworkflow.HandlerAgent {
					continue
				}
				if s.Handler.ID == "" {
					add("WFD02", LevelWarning, wf.Name, s.StatusKey,
						fmt.Sprintf("%q of the active workflow %q names an agent handler with no agent set.", s.StatusKey, wf.Name),
						"Pick the agent for the step.")
					continue
				}
				a, ok := in.Agents[s.Handler.ID]
				if p := s.Handler.Preset; p != "" && p != agentpreset.BaseName && in.Presets != nil && ok && !a.Hidden && !a.Archived && !in.Presets[s.Handler.ID][p] {
					add("WFD02", LevelWarning, wf.Name, s.StatusKey,
						fmt.Sprintf("%q of the active workflow %q names preset %q, which agent %s does not have.", s.StatusKey, wf.Name, p, s.Handler.ID),
						"Create the preset on the agent or pick another preset; the run falls back to the agent's own settings.")
				}
				switch {
				case ok && a.Hidden:
				case !ok:
					add("WFD02", LevelWarning, wf.Name, s.StatusKey,
						fmt.Sprintf("%q of the active workflow %q names agent %s, which does not exist.", s.StatusKey, wf.Name, s.Handler.ID),
						"Pick a live agent for the step.")
				case a.Archived:
					add("WFD02", LevelWarning, wf.Name, s.StatusKey,
						fmt.Sprintf("%q of the active workflow %q names agent %s, which is archived.", s.StatusKey, wf.Name, s.Handler.ID),
						"Pick a live agent for the step.")
				}
			}
		}
	}

	// WFD03: work waiting in a project that is paused.
	for _, p := range in.PausedProjects {
		if p.TodoIssues > 0 {
			add("WFD03", LevelWarning, "", "",
				fmt.Sprintf("Project %q is paused but holds %d todo issue(s); a paused project admits no agent runs.", p.Name, p.TodoIssues),
				"Resume the project or move the issues to an active project.")
		}
	}
	return out
}
