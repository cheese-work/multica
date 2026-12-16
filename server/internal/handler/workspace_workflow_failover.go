package handler

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/workflowfailover"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// workflow_failover is a governed setting: it changes only through the
// workspace.settings.patch card, so a generic settings save keeps the stored
// value and a machine cannot enable it directly.
func reconcileWorkflowFailover(stored, incoming map[string]any) {
	delete(incoming, workflowfailover.SettingsKey)
	if v, ok := stored[workflowfailover.SettingsKey]; ok {
		incoming[workflowfailover.SettingsKey] = v
	}
}

// checkWorkflowFailoverBindings refuses a patch whose workflow_failover names
// an agent outside the workspace, or an alternate whose runtime pin is not the
// runtime the agent is bound to now. It runs when the card is filed and again
// when it is approved.
func checkWorkflowFailoverBindings(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, patch map[string]json.RawMessage) error {
	raw := patch[workflowfailover.SettingsKey]
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	cfg, err := workflowfailover.Parse(raw)
	if err != nil {
		return settingsInvalid("%v", err)
	}
	for primary, alternatives := range cfg.Routes {
		if _, err := workflowFailoverAgent(ctx, q, workspaceID, primary); err != nil {
			return err
		}
		for _, alternative := range alternatives {
			agent, err := workflowFailoverAgent(ctx, q, workspaceID, alternative.AgentID)
			if err != nil {
				return err
			}
			runtimeID, err := util.ParseUUID(alternative.RuntimeID)
			if err != nil || !agent.RuntimeID.Valid || agent.RuntimeID != runtimeID {
				return settingsInvalid("%s: agent %s is not bound to runtime %s", workflowfailover.SettingsKey, alternative.AgentID, alternative.RuntimeID)
			}
			if _, err := q.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{ID: runtimeID, WorkspaceID: workspaceID}); err != nil {
				return settingsInvalid("%s: runtime %s is not a runtime of this workspace", workflowfailover.SettingsKey, alternative.RuntimeID)
			}
		}
	}
	return nil
}

func workflowFailoverAgent(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, id string) (db.Agent, error) {
	agentID, err := util.ParseUUID(id)
	if err == nil {
		var agent db.Agent
		if agent, err = q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID}); err == nil {
			return agent, nil
		}
	}
	return db.Agent{}, settingsInvalid("%s names %s, which is not an agent of this workspace", workflowfailover.SettingsKey, id)
}
