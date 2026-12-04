package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/agentconfig"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func executeAgentCreateAction(ctx context.Context, execution decisionActionExecution) (json.RawMessage, error) {
	var params decisionaction.AgentCreateParams
	if err := json.Unmarshal(execution.Action.Params, &params); err != nil {
		return nil, err
	}
	if !execution.Runtime.ID.Valid || execution.Runtime.WorkspaceID != execution.Action.WorkspaceID {
		return nil, actionFailure{Code: "stale_base", Message: "the requested runtime is no longer available"}
	}
	member, err := execution.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID: execution.Approver.UserID, WorkspaceID: execution.Action.WorkspaceID,
	})
	if err != nil {
		return nil, err
	}
	if !canUseRuntimeForAgent(member, execution.Runtime) {
		return nil, actionFailure{Code: "stale_base", Message: "the requested runtime is no longer available"}
	}
	starters := make([]AgentConversationStarter, len(params.ConversationStarters))
	for i, starter := range params.ConversationStarters {
		starters[i] = AgentConversationStarter(starter)
	}
	starters, err = normaliseAgentConversationStarters(starters)
	if err != nil {
		return nil, actionFailure{Code: "invalid_conversation_starters", Message: err.Error()}
	}
	if message := rejectedRuntimeOption(execution.Runtime.Provider, decisionaction.AgentCopyParams{
		Model: params.Model, ThinkingLevel: params.ThinkingLevel, ServiceTier: params.ServiceTier,
	}); message != "" {
		return nil, actionFailure{Code: "invalid_runtime_option", Message: message}
	}
	startersJSON, err := json.Marshal(starters)
	if err != nil {
		return nil, err
	}
	customArgs, err := json.Marshal(params.CustomArgs)
	if err != nil {
		return nil, err
	}
	maxConcurrent := params.MaxConcurrentTasks
	if maxConcurrent == 0 {
		maxConcurrent = agentconfig.DefaultMaxConcurrentTasks
	}
	created, err := execution.Queries.CreateAgent(ctx, db.CreateAgentParams{
		WorkspaceID: execution.Action.WorkspaceID,
		Name:        params.Name, Description: params.Description, Instructions: params.Instructions,
		AvatarUrl:   pgtype.Text{String: randomAgentEmojiAvatar(), Valid: true},
		RuntimeMode: execution.Runtime.RuntimeMode, RuntimeConfig: []byte("{}"), RuntimeID: execution.Runtime.ID,
		Visibility: "private", PermissionMode: "private", MaxConcurrentTasks: maxConcurrent,
		OwnerID: execution.Approver.UserID, CustomEnv: []byte("{}"), CustomArgs: customArgs,
		Model:                pgtype.Text{String: params.Model, Valid: params.Model != ""},
		ThinkingLevel:        pgtype.Text{String: params.ThinkingLevel, Valid: params.ThinkingLevel != ""},
		ServiceTier:          pgtype.Text{String: params.ServiceTier, Valid: params.ServiceTier != ""},
		ConversationStarters: startersJSON,
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "agent_workspace_name_unique" {
		return nil, actionFailure{Code: "stale_base", Message: fmt.Sprintf("an agent named %q already exists in this workspace", params.Name)}
	}
	if err != nil {
		return nil, err
	}
	for _, rawID := range params.SkillIDs {
		skillID, err := parseUUIDString(rawID)
		if err != nil {
			return nil, actionFailure{Code: "invalid_skill", Message: "a proposed skill is no longer available"}
		}
		if err := execution.Queries.AddAgentSkill(ctx, db.AddAgentSkillParams{AgentID: created.ID, SkillID: skillID}); err != nil {
			return nil, actionFailure{Code: "stale_base", Message: "a proposed skill is no longer available"}
		}
	}
	return json.Marshal(map[string]string{"agent_id": uuidToString(created.ID), "name": created.Name})
}
