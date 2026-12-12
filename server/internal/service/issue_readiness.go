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

// TodoSkipPolicy configures workspace-specific exceptions to the Readiness=ready
// todo triage bypass via workspace.settings["todo_skip"].
type TodoSkipPolicy struct {
	BlockedLabels           []string `json:"blocked_labels"`
	AllowedHostLabels       []string `json:"allowed_host_labels"`
	BlockedAssigneePrefixes []string `json:"blocked_assignee_prefixes"`
}

// TodoSkipPolicyForWorkspace reads optional workspace.settings["todo_skip"].
// Missing or malformed entries fall back to empty (fail-closed for all host:* labels).
func TodoSkipPolicyForWorkspace(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID) (TodoSkipPolicy, error) {
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return TodoSkipPolicy{}, err
	}
	var root struct {
		TodoSkip TodoSkipPolicy `json:"todo_skip"`
	}
	if len(ws.Settings) > 0 {
		_ = json.Unmarshal(ws.Settings, &root)
	}
	return root.TodoSkip, nil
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
// triage/routing instead of skipping straight into in_progress. Any host:*
// label blocks the bypass unless explicitly listed in policy.AllowedHostLabels.
func HasTodoBypassBlockerLabel(labels []db.IssueLabel, policy TodoSkipPolicy) bool {
	return slices.ContainsFunc(labels, func(l db.IssueLabel) bool {
		lower := strings.ToLower(strings.TrimSpace(l.Name))
		switch lower {
		case "investigating", "needs-info":
			return true
		}
		for _, blocked := range policy.BlockedLabels {
			if lower == strings.ToLower(strings.TrimSpace(blocked)) {
				return true
			}
		}
		if strings.HasPrefix(lower, "host:") {
			for _, allowed := range policy.AllowedHostLabels {
				if lower == strings.ToLower(strings.TrimSpace(allowed)) {
					return false
				}
			}
			return true
		}
		return false
	})
}

func matchesBlockedAssigneePrefix(name string, prefixes []string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, p := range prefixes {
		prefix := strings.ToLower(strings.TrimSpace(p))
		if prefix != "" && strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// EligibleTodoSkipAssignee reports whether an assignee may receive the
// direct in_progress handoff when bypassing the todo triage hop. When the
// in_progress step resolves to a concrete agent (expectedAgentID), any distinct
// pre-assigned agent stays in todo rather than bypassing or overriding routing.
func EligibleTodoSkipAssignee(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, assigneeType string, assigneeID, expectedAgentID pgtype.UUID, hasExpectedAgent bool, policy TodoSkipPolicy) (bool, error) {
	if !assigneeID.Valid {
		return false, nil
	}
	switch assigneeType {
	case "agent":
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: assigneeID, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if matchesBlockedAssigneePrefix(agent.Name, policy.BlockedAssigneePrefixes) {
			return false, nil
		}
		if hasExpectedAgent && assigneeID != expectedAgentID {
			return false, nil
		}
		return true, nil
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
