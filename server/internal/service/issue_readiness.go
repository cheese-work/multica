package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const readinessPropertyName = "Readiness"

type readinessPropertyConfig struct {
	Options []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"options"`
}

// HasIssueReadinessReady reports whether the workspace defines an active
// select property named "Readiness" and the given properties JSON selects its
// "ready" option. Missing, ambiguous, archived, or non-"ready" values fail
// closed (false).
func HasIssueReadinessReady(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, rawProperties []byte) (bool, error) {
	defs, err := q.ListIssuePropertyDefinitions(ctx, db.ListIssuePropertyDefinitionsParams{WorkspaceID: workspaceID})
	if err != nil {
		return false, err
	}
	var prop *db.IssueProperty
	for i := range defs {
		if defs[i].ArchivedAt.Valid || defs[i].Type != "select" || !strings.EqualFold(defs[i].Name, readinessPropertyName) {
			continue
		}
		if prop != nil {
			// Ambiguous Readiness property definitions: fail closed.
			return false, nil
		}
		prop = &defs[i]
	}
	if prop == nil {
		return false, nil
	}
	var cfg readinessPropertyConfig
	if err := json.Unmarshal(prop.Config, &cfg); err != nil {
		return false, nil
	}
	var values map[string]json.RawMessage
	if len(rawProperties) == 0 || json.Unmarshal(rawProperties, &values) != nil {
		return false, nil
	}
	rawVal, ok := values[util.UUIDToString(prop.ID)]
	if !ok {
		return false, nil
	}
	var optionID string
	if json.Unmarshal(rawVal, &optionID) != nil || optionID == "" {
		return false, nil
	}
	for _, opt := range cfg.Options {
		if opt.ID == optionID {
			return strings.EqualFold(strings.TrimSpace(opt.Name), "ready"), nil
		}
	}
	return false, nil
}

// HasTodoBypassBlockerLabel reports whether any label requires normal todo
// triage/routing instead of skipping straight into in_progress.
func HasTodoBypassBlockerLabel(labels []db.IssueLabel) bool {
	return slices.ContainsFunc(labels, func(l db.IssueLabel) bool {
		switch strings.ToLower(strings.TrimSpace(l.Name)) {
		case "investigating", "needs-info", "host:c00", "host:macbook":
			return true
		}
		return false
	})
}

// IsNonX99HostAgentName reports whether an agent name routes to C00 or MacBook
// rather than X99, which todo triage must keep in todo.
func IsNonX99HostAgentName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(lower, "c00-") || strings.HasPrefix(lower, "mbp-")
}

// ActiveNonHostAgent reports whether agentID is an active workspace agent
// eligible to run on the default X99 execution lane.
func ActiveNonHostAgent(ctx context.Context, q *db.Queries, workspaceID, agentID pgtype.UUID) (bool, error) {
	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !IsNonX99HostAgentName(agent.Name), nil
}

// EligibleTodoSkipAssignee reports whether an assignee may receive the
// direct in_progress handoff when bypassing the todo triage hop.
func EligibleTodoSkipAssignee(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, assigneeType string, assigneeID pgtype.UUID) (bool, error) {
	if !assigneeID.Valid {
		return false, nil
	}
	switch assigneeType {
	case "agent":
		return ActiveNonHostAgent(ctx, q, workspaceID, assigneeID)
	case "squad":
		squad, err := q.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: assigneeID, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && squad.ArchivedAt.Valid) {
			return false, nil
		}
		return err == nil, err
	default:
		return false, nil
	}
}
