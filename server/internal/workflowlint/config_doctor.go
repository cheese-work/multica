package workflowlint

import (
	"fmt"
	"slices"
	"strings"

	"github.com/multica-ai/multica/server/internal/agentpreset"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
)

// The config doctor rules (CHE-12607, /learn v3 L4). They read workspace config
// the caller loaded, make no LLM call, and catch drift that otherwise breaks a
// run without an error:
//
//	WF017  a step names a preset its handler agent does not have, so the run
//	       silently uses the base settings (agentpreset.Resolve skips it);
//	WF018  an agent is both a capability_routing author and a Router
//	       (primary, fallback or per-status override of
//	       background_agents.routing), the overlap that poisoned
//	       routerAgentSet() author selection.

// lintPreset is WF017. It skips when the caller loaded no presets (nil
// Agent.Presets) or may not see the agent.
func (l *linter) lintPreset(s issueworkflow.Step, env Env) {
	p := s.Handler.Preset
	if p == "" || p == agentpreset.BaseName || env.Agents == nil || s.Handler.ID == "" {
		return
	}
	switch s.Handler.Type {
	case issueworkflow.HandlerAgent:
	default:
		return
	}
	a, ok := env.Agents[s.Handler.ID]
	if !ok || a.Hidden || a.Presets == nil || slices.Contains(a.Presets, p) {
		return
	}
	l.add("WF017", LevelWarning, &s, fmt.Sprintf("The preset %q of %q is not configured on its handler agent, so a run on this step silently uses the agent's base settings.", p, s.StatusKey),
		"Create the preset on the agent, or pick one the agent has, or clear the preset.")
}

// lintRouterOverlap is WF018, once per workflow that has an author step (the
// steps whose assignee capability_routing decides). Nil AuthorAgents or
// RouterAgents skips it.
func (l *linter) lintRouterOverlap(env Env) {
	if env.AuthorAgents == nil || env.RouterAgents == nil {
		return
	}
	var step *issueworkflow.Step
	for i := range l.def.Steps {
		if l.def.Steps[i].Handler.Type == issueworkflow.HandlerAuthor {
			step = &l.def.Steps[i]
			break
		}
	}
	if step == nil {
		return
	}
	var ids []string
	for id := range env.AuthorAgents {
		if _, both := env.RouterAgents[id]; both {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		l.add("WF018", LevelWarning, step, fmt.Sprintf("Agent %s is both a capability_routing author (%s) and a Router (%s), so routing its own work poisons author selection.",
			id, strings.Join(env.AuthorAgents[id], ", "), env.RouterAgents[id]),
			"Remove the agent from background_agents.routing (primary, fallback or overrides) or from capability_routing author.")
	}
}
