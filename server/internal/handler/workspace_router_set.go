package handler

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Router disqualification report (CHE-12670). Which agents are Routers is
// decided by RoutingAgentConfig.RouterAgentIDs (CHE-12570); this file names the
// setting behind it so a refusal tells the operator what to change.

const (
	routerSourcePrimary  = "background_agents.routing.agent_id"
	routerSourceFallback = "background_agents.routing.fallback_agent_id"
)

func routerSourceOverride(key string) string {
	return fmt.Sprintf("background_agents.routing.overrides[%q]", key)
}

// routerSource is the setting that makes agent a Router for the workflow with
// this scope, or "" when none does. It mirrors RouterAgentIDs.
func routerSource(cfg RoutingAgentConfig, scope string, agent pgtype.UUID) string {
	if cfg.AgentID == "" {
		return ""
	}
	is := func(raw string) bool {
		id, err := util.ParseUUID(raw)
		return err == nil && id.Valid && id == agent
	}
	if is(cfg.AgentID) {
		return routerSourcePrimary
	}
	if is(cfg.FallbackAgentID) {
		return routerSourceFallback
	}
	if key := cfg.RouterOverrideKey(scope, is); key != "" {
		return routerSourceOverride(key)
	}
	return ""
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

// Reason says why no author resolved, without the outcome: a caller states its
// own (a refused move keeps the status; a decision resume may land in blocked).
func (e *routerHasNoAuthorError) Reason() string {
	routed := "capability_routing names no author for this issue type"
	if e.Author != "" {
		routed = fmt.Sprintf("capability_routing names author %s", e.Author)
	}
	typ := e.IssueType
	if typ == "" {
		typ = "default"
	}
	return fmt.Sprintf("agent %s is the workspace Router through %s, so it cannot implement, and no other author resolved for this step (type %q: %s). Change %s, or name another author in handoff_assignee",
		e.AgentID, e.Source, typ, routed, e.Source)
}

// Error is the reason plus the outcome of a refused move, which keeps the
// issue where it was.
func (e *routerHasNoAuthorError) Error() string {
	return e.Reason() + "; the move is refused and the issue keeps its status"
}

// newRouterHasNoAuthorError names the Router agent and the setting behind it.
func newRouterHasNoAuthorError(ctx context.Context, q *db.Queries, ws pgtype.UUID, scope, title string, agent pgtype.UUID) *routerHasNoAuthorError {
	e := &routerHasNoAuthorError{AgentID: util.UUIDToString(agent)}
	if cfg, err := loadRoutingAgent(ctx, q, ws); err == nil {
		e.Source = routerSource(cfg, scope, agent)
	}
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
