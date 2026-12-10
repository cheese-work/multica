package handler

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/agentrolescope"
	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/workflowfailover"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	reasonCodeReviewerPoolExhaustedByBreaker = "reviewer_pool_exhausted_by_breaker"
	reviewerPoolExhaustedByBreakerReason     = reviewGateDiversityNotSatisfiable + ": reviewer pool exhausted by breaker"
)

// isBreakerExhausted reports the typed breaker-exhaustion cause.
func (e *ReviewIndependenceError) isBreakerExhausted() bool {
	return e != nil && e.ReasonCode == reasonCodeReviewerPoolExhaustedByBreaker
}

// failoverReviewerFinal applies the workflow_failover route of the original
// automatic reviewer (CHE-11538). The candidate universe is the original plus
// its single route intersected with the configured reviewer pool; no other
// healthy reviewer is eligible. It returns the final reviewer, or a typed
// refusal when no candidate is eligible and an otherwise independent,
// role/access-qualified one was held by its provider breaker. A nil refusal
// with the original ID means baseline semantics. Behind the internal seam.
func (h *Handler) failoverReviewerFinal(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, title string, parentID pgtype.UUID, g *reviewerGuard, original pgtype.UUID) (pgtype.UUID, *ReviewIndependenceError, error) {
	if !h.workflowFailoverFinalDecision || !original.Valid {
		return original, nil, nil
	}
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return original, nil, err
	}
	var settings map[string]any
	if len(ws.Settings) > 0 {
		_ = json.Unmarshal(ws.Settings, &settings)
	}
	cfg, cfgErr := workflowfailover.FromSettings(settings)
	if cfgErr != nil || !cfg.Enabled {
		return original, nil, nil
	}
	route := cfg.Routes[util.UUIDToString(original)]
	if len(route) == 0 {
		return original, nil, nil
	}

	pool := map[string]bool{}
	for _, entry := range capabilityrouting.FromSettings(settings) {
		for _, id := range entry.Reviewers {
			pool[id] = true
		}
	}
	roleScope := agentrolescope.FromSettings(settings)
	parentIdent := ""
	if parentID.Valid {
		if parent, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: parentID, WorkspaceID: workspaceID}); err == nil {
			parentIdent = fmt.Sprintf("%s-%d", ws.IssuePrefix, parent.Number)
		}
	}
	reviewClass := roleScope.ReviewClassOf(title, parentIdent)

	type cand struct {
		id        string
		runtimeID string // required binding of an alternate; empty for the original
	}
	universe := []cand{{id: util.UUIDToString(original)}}
	for _, alt := range route {
		if alt.AgentID != universe[0].id && pool[alt.AgentID] {
			universe = append(universe, cand{id: alt.AgentID, runtimeID: alt.RuntimeID})
		}
	}

	breakerHeld := false
	for _, c := range universe {
		agentID, err := util.ParseUUID(c.id)
		if err != nil {
			continue
		}
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
		if err != nil || agent.ArchivedAt.Valid {
			continue
		}
		if c.runtimeID != "" {
			if util.UUIDToString(agent.RuntimeID) != c.runtimeID {
				continue
			}
			if _, scoped := roleScope.Scope(c.id); scoped && !roleScope.Allows(c.id, reviewClass) {
				continue
			}
		}
		if g.check(ctx, q, agent) != nil {
			continue
		}
		provider, known := service.ResolveModelProvider(agent.Model.String)
		if known {
			admit, err := service.ProviderBreakerAdmit(ctx, q, workspaceID, provider)
			if err != nil {
				return original, nil, err
			}
			if admit == "hold" {
				breakerHeld = true
				continue
			}
		}
		if !service.BackgroundAgentReachable(ctx, q, bgagents.Routing, workspaceID, c.id) {
			continue
		}
		return agentID, nil, nil
	}
	if !breakerHeld {
		return original, nil, nil
	}
	refusal := g.refusal(reviewerPoolExhaustedByBreakerReason)
	refusal.ReasonCode = reasonCodeReviewerPoolExhaustedByBreaker
	return pgtype.UUID{}, refusal, nil
}

