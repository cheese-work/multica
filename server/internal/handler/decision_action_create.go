package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/agentconfig"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/service"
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
	if !service.RuntimeAllowsUser(execution.Runtime, member.UserID) {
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
	avatarURL := randomAgentEmojiAvatar()
	if params.AvatarURL != nil && strings.TrimSpace(*params.AvatarURL) != "" {
		if execution.AvatarURLAuthorizer == nil {
			return nil, actionFailure{Code: "invalid_avatar", Message: "avatar authorization is unavailable"}
		}
		accepted, ok := execution.AvatarURLAuthorizer(ctx, *params.AvatarURL)
		if !ok {
			return nil, actionFailure{Code: "invalid_avatar", Message: "avatar_url must reference a standalone image upload"}
		}
		avatarURL = accepted
	}
	slots := []decisionaction.SecretSlot{}
	if err := json.Unmarshal(execution.Action.SecretSlots, &slots); err != nil {
		return nil, err
	}
	customEnv := map[string]string{}
	var runtimeConfig any = map[string]any{}
	var mcpConfig json.RawMessage
	for _, slot := range slots {
		value, ok := execution.Secrets[slot.Slot]
		if !ok || value == "" {
			return nil, errSecretsMismatch
		}
		switch slot.Target.Field {
		case "custom_env":
			customEnv[slot.Target.EnvKey] = value
		case "runtime_config":
			if err := json.Unmarshal([]byte(value), &runtimeConfig); err != nil {
				return nil, actionFailure{Code: "invalid_runtime_config", Message: "runtime_config must be valid JSON"}
			}
			if runtimeConfig == nil {
				runtimeConfig = map[string]any{}
			}
		case "mcp_config":
			if !json.Valid([]byte(value)) {
				return nil, actionFailure{Code: "invalid_mcp_config", Message: "mcp_config must be valid JSON"}
			}
			mcpConfig = json.RawMessage(value)
		}
	}
	if len(customEnv) == 0 {
		customEnv = nil
	}
	if runtimeConfig != nil {
		preserveMaskedGatewayToken(runtimeConfig, nil)
		if err := validateCompactConfig(runtimeConfig); err != nil {
			return nil, actionFailure{Code: "invalid_runtime_config", Message: err.Error()}
		}
	}
	customEnvJSON, err := json.Marshal(customEnv)
	if err != nil {
		return nil, err
	}
	runtimeConfigJSON, err := json.Marshal(runtimeConfig)
	if err != nil {
		return nil, err
	}
	if execution.Runtime.Provider == "qoder_cloud" {
		if err := validateQoderAgentConfig(runtimeConfigJSON); err != nil {
			return nil, actionFailure{Code: "invalid_runtime_config", Message: err.Error()}
		}
		overrides := qoderOverrides{customEnv: len(customEnv), customArgs: len(params.CustomArgs), mcpConfig: mcpConfig, model: params.Model, thinkingLevel: params.ThinkingLevel, serviceTier: params.ServiceTier, skills: len(params.SkillIDs)}
		if err := overrides.validate(); err != nil {
			return nil, actionFailure{Code: "invalid_runtime_config", Message: err.Error()}
		}
	}
	legacyVisibility := params.Visibility
	if legacyVisibility == "" {
		legacyVisibility = permissionModePrivate
	}
	permission, _, err := parsePermissionInput(execution.Action.WorkspaceID, params.PermissionMode,
		toInvocationTargetDTOs(params.InvocationTargets), params.PermissionMode != nil, params.InvocationTargets != nil, &legacyVisibility)
	if err != nil {
		return nil, actionFailure{Code: "invalid_permissions", Message: err.Error()}
	}
	if agentInvocationMembersAdds(permissionModePrivate, nil, permission) && execution.RequireAgentInvocationMembers != nil && !execution.RequireAgentInvocationMembers(ctx) {
		return nil, actionFailure{Code: featureLockedCode, Message: "agent invocation members are not available for this workspace"}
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
	allowlist := normaliseComposioToolkitAllowlist(params.ComposioToolkitAllowlist)
	if !execution.ComposioMCPAppsEnabled {
		allowlist = nil
	}
	for _, rawID := range params.SkillIDs {
		skillID, err := parseUUIDString(rawID)
		if err != nil {
			return nil, actionFailure{Code: "stale_base", Message: "a proposed skill is no longer available"}
		}
		if _, err := execution.Queries.GetSkillInWorkspace(ctx, db.GetSkillInWorkspaceParams{ID: skillID, WorkspaceID: execution.Action.WorkspaceID}); err != nil {
			return nil, actionFailure{Code: "stale_base", Message: "a proposed skill is no longer available"}
		}
	}
	created, err := createAgentWithSecrets(ctx, execution.Queries, execution.AgentSecrets, db.CreateAgentParams{
		WorkspaceID: execution.Action.WorkspaceID,
		Name:        params.Name, Description: params.Description, Instructions: params.Instructions,
		AvatarUrl:   pgtype.Text{String: avatarURL, Valid: true},
		RuntimeMode: execution.Runtime.RuntimeMode, RuntimeConfig: runtimeConfigJSON, RuntimeID: execution.Runtime.ID,
		Visibility: permission.legacyVisibility(), PermissionMode: permission.mode, MaxConcurrentTasks: maxConcurrent,
		OwnerID:                  execution.Approver.UserID,
		Model:                    pgtype.Text{String: params.Model, Valid: params.Model != ""},
		ThinkingLevel:            pgtype.Text{String: params.ThinkingLevel, Valid: params.ThinkingLevel != ""},
		ServiceTier:              pgtype.Text{String: params.ServiceTier, Valid: params.ServiceTier != ""},
		ConversationStarters:     startersJSON,
		ComposioToolkitAllowlist: allowlist,
	}, customEnvJSON, customArgs, mcpConfig)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "agent_workspace_name_unique" {
		return nil, actionFailure{Code: "stale_base", Message: fmt.Sprintf("an agent named %q already exists in this workspace", params.Name)}
	}
	if err != nil {
		return nil, err
	}
	if err := replaceInvocationTargetsWithQueries(ctx, execution.Queries, created.ID, execution.Approver.UserID, permission.targets); err != nil {
		return nil, err
	}
	if len(allowlist) > 0 {
		if err := syncAgentAppsFromAllowlist(ctx, execution.Queries, created, allowlist, execution.Approver.UserID); err != nil {
			return nil, err
		}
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

func toInvocationTargetDTOs(in []decisionaction.InvocationTarget) []AgentInvocationTargetDTO {
	if in == nil {
		return nil
	}
	out := make([]AgentInvocationTargetDTO, len(in))
	for i, target := range in {
		out[i] = AgentInvocationTargetDTO{TargetType: target.TargetType, TargetID: target.TargetID}
	}
	return out
}
