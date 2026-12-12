package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Router set (CHE-12075, CHE-12670). The Router never implements, so an agent
// the workspace names as Router is refused an author step. Only the primary
// and the fallback are Routers for certain. A per-status override names an
// agent for one routing step; it makes that agent a Router only while it can
// still route: the override names a routing step (one of the configured
// statuses), its workflow is live, and the agent is not also a
// capability_routing author. Otherwise a stale override on an unused workflow
// would silently disqualify an author workspace-wide.

const (
	routerSourcePrimary  = "background_agents.routing.agent_id"
	routerSourceFallback = "background_agents.routing.fallback_agent_id"
)

func routerSourceOverride(key string) string {
	return fmt.Sprintf("background_agents.routing.overrides[%q]", key)
}

// overrideStatus is the status an override key names: "<workflow id>:<status>"
// or a bare status.
func overrideStatus(key string) string {
	if _, status, scoped := strings.Cut(key, ":"); scoped {
		return status
	}
	return key
}

// routerSources maps each Router agent to the setting that makes it one.
// authors maps an agent to the capability_routing setting naming it an author;
// overrideLive says whether an override key still points at a workflow that is
// in use (nil: every key does). Routing off means no Routers.
func routerSources(cfg RoutingAgentConfig, authors map[pgtype.UUID]string, overrideLive func(key string) bool) map[pgtype.UUID]string {
	out := map[pgtype.UUID]string{}
	if cfg.AgentID == "" {
		return out
	}
	add := func(raw, source string) {
		if id, err := util.ParseUUID(raw); err == nil && id.Valid {
			if _, seen := out[id]; !seen {
				out[id] = source
			}
		}
	}
	statuses := cfg.Statuses
	if len(statuses) == 0 {
		statuses = defaultRoutingStatuses
	}
	add(cfg.AgentID, routerSourcePrimary)
	add(cfg.FallbackAgentID, routerSourceFallback)
	keys := make([]string, 0, len(cfg.Overrides))
	for key := range cfg.Overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		id, err := util.ParseUUID(cfg.Overrides[key])
		if err != nil || !id.Valid {
			continue
		}
		if _, isAuthor := authors[id]; isAuthor {
			continue // an explicit author is not disqualified by an override
		}
		if !slices.Contains(statuses, overrideStatus(key)) {
			continue // a step that is not a routing step does not route
		}
		if overrideLive != nil && !overrideLive(key) {
			continue
		}
		add(cfg.Overrides[key], routerSourceOverride(key))
	}
	return out
}

// capabilityAuthors maps each agent named as an author in capability_routing
// to its first setting path, by issue type order.
func capabilityAuthors(settings map[string]any) map[pgtype.UUID]string {
	table := capabilityrouting.FromSettings(settings)
	types := make([]string, 0, len(table))
	for typ := range table {
		types = append(types, typ)
	}
	sort.Strings(types)
	out := map[pgtype.UUID]string{}
	for _, typ := range types {
		if id, err := util.ParseUUID(table[typ].Author); err == nil && id.Valid {
			if _, seen := out[id]; !seen {
				out[id] = fmt.Sprintf("capability_routing.%s.author", typ)
			}
		}
	}
	return out
}

// liveOverrideKeys reports which override keys point at a workflow in
// use: a bare status key always does; a scoped key does when its workflow
// exists in the workspace and a live project runs it (the Default workflow
// when a project names none) or another used workflow runs it as a sub-workflow.
func liveOverrideKeys(ctx context.Context, q *db.Queries, ws pgtype.UUID, keys []string) (func(string) bool, error) {
	scoped := false
	for _, key := range keys {
		if strings.Contains(key, ":") {
			scoped = true
		}
	}
	if !scoped {
		return func(string) bool { return true }, nil
	}
	rows, err := q.ListIssueWorkflows(ctx, ws)
	if err != nil {
		return nil, err
	}
	projects, err := q.ListProjects(ctx, db.ListProjectsParams{WorkspaceID: ws})
	if err != nil {
		return nil, err
	}
	known := map[string]db.IssueWorkflow{}
	defaultID := ""
	for _, row := range rows {
		id := util.UUIDToString(row.ID)
		known[id] = row
		if row.IsDefault {
			defaultID = id
		}
	}
	used := map[string]bool{}
	for _, p := range projects {
		id := util.UUIDToString(p.WorkflowID)
		if _, ok := known[id]; !p.WorkflowID.Valid || !ok {
			id = defaultID
		}
		if id != "" {
			used[id] = true
		}
	}
	// A sub-workflow of a used workflow is used; follow references to a fixpoint.
	for changed := true; changed; {
		changed = false
		for id := range used {
			def, err := issueworkflow.Decode(known[id])
			if err != nil {
				continue
			}
			for _, step := range def.Steps {
				if step.SubWorkflow != nil && !used[step.SubWorkflow.WorkflowID] {
					if _, ok := known[step.SubWorkflow.WorkflowID]; ok {
						used[step.SubWorkflow.WorkflowID], changed = true, true
					}
				}
			}
		}
	}
	return func(key string) bool {
		scope, _, isScoped := strings.Cut(key, ":")
		return !isScoped || used[scope]
	}, nil
}

// routerAgentSources loads the setting and returns each Router agent's source.
// Nothing is a Router when routing is off or unreadable.
func routerAgentSources(ctx context.Context, q *db.Queries, ws pgtype.UUID) map[pgtype.UUID]string {
	row, err := q.GetWorkspace(ctx, ws)
	if err != nil {
		return map[pgtype.UUID]string{}
	}
	var settings map[string]any
	_ = json.Unmarshal(row.Settings, &settings)
	cfg := routingAgentFromSettings(settings)
	if cfg.AgentID == "" {
		return map[pgtype.UUID]string{}
	}
	keys := make([]string, 0, len(cfg.Overrides))
	for key := range cfg.Overrides {
		keys = append(keys, key)
	}
	live, err := liveOverrideKeys(ctx, q, ws, keys)
	if err != nil {
		live = nil // unreadable usage: keep every override, the safe side for "Router never implements"
	}
	return routerSources(cfg, capabilityAuthors(settings), live)
}

// routerAgentSet returns a predicate for the workspace's Router agents: the
// primary, the fallback and each override that still routes (CHE-12075,
// CHE-12670). Nothing is a Router when routing is off or unreadable.
func routerAgentSet(ctx context.Context, q *db.Queries, ws pgtype.UUID) func(pgtype.UUID) bool {
	ids := routerAgentSources(ctx, q, ws)
	return func(id pgtype.UUID) bool { _, ok := ids[id]; return ok }
}

// routerHasNoAuthorError is errRouterHasNoAuthor with the facts an operator
// needs: which agent was disqualified, by which setting, and what
// capability_routing names for the issue type (CHE-12670). errors.Is still
// matches errRouterHasNoAuthor.
type routerHasNoAuthorError struct {
	AgentID   string
	Source    string // the setting that makes AgentID a Router
	IssueType string
	Author    string // capability_routing author id for IssueType, "" when none
}

func (e *routerHasNoAuthorError) Is(target error) bool { return target == errRouterHasNoAuthor }

func (e *routerHasNoAuthorError) Error() string {
	routed := "capability_routing names no author for this issue type"
	if e.Author != "" {
		routed = fmt.Sprintf("capability_routing names author %s", e.Author)
	}
	typ := e.IssueType
	if typ == "" {
		typ = "default"
	}
	return fmt.Sprintf("agent %s is the workspace Router through %s, so it cannot implement, and no other author resolved for this step (type %q: %s); the move is refused and the issue keeps its status. Change %s, or name another author in handoff_assignee",
		e.AgentID, e.Source, typ, routed, e.Source)
}

// newRouterHasNoAuthorError names the Router agent and the setting behind it.
func newRouterHasNoAuthorError(ctx context.Context, q *db.Queries, ws pgtype.UUID, title string, agent pgtype.UUID) error {
	e := &routerHasNoAuthorError{AgentID: util.UUIDToString(agent), Source: routerAgentSources(ctx, q, ws)[agent]}
	if e.Source == "" {
		e.Source = routerSourcePrimary
	}
	e.IssueType, _ = issueworkflow.TitleType(title)
	if row, err := q.GetWorkspace(ctx, ws); err == nil {
		var settings map[string]any
		_ = json.Unmarshal(row.Settings, &settings)
		if entry, ok := capabilityrouting.FromSettings(settings).For(e.IssueType); ok {
			e.Author = entry.Author
		}
	}
	return e
}
