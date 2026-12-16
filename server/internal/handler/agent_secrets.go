package handler

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/agentsecret"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// This file is the only place in the handler package that reads or writes the
// raw secret-bearing columns: agent.custom_env / custom_args / mcp_config and
// workspace_mcp_server.config, plus their *_sealed siblings. Everything else
// goes through these helpers so a sealed value is never mistaken for the
// plaintext one (TestAgentSecretColumnsOnlyAccessedThroughCodec enforces it).

var (
	agentEnvPlaceholder  = []byte("{}")
	agentArgsPlaceholder = []byte("[]")
)

func logAgentSecretReadFailure(field agentsecret.Field, rowID pgtype.UUID, err error) {
	// err is one of the agentsecret sentinels and never carries row bytes.
	slog.Error("agent secret: cannot open sealed value", "field", string(field), "row_id", uuidToString(rowID), "error", err)
}

func readAgentCustomEnvWith(codec *agentsecret.Codec, a db.Agent) (map[string]string, error) {
	raw, err := codec.Read(agentsecret.FieldAgentCustomEnv, a.WorkspaceID, a.CustomEnv, a.CustomEnvSealed)
	if err != nil {
		logAgentSecretReadFailure(agentsecret.FieldAgentCustomEnv, a.ID, err)
		return nil, err
	}
	out := map[string]string{}
	if len(raw) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		slog.Warn("failed to unmarshal agent custom_env", "agent_id", uuidToString(a.ID), "error", err)
		return map[string]string{}, nil
	}
	if out == nil {
		return map[string]string{}, nil
	}
	return out, nil
}

func writeAgentCustomEnvWith(ctx context.Context, codec *agentsecret.Codec, queries *db.Queries, a db.Agent, env map[string]string) (db.Agent, error) {
	raw, err := json.Marshal(env)
	if err != nil {
		return db.Agent{}, err
	}
	envBytes, envSealed, err := codec.Write(agentsecret.FieldAgentCustomEnv, a.WorkspaceID, raw, agentEnvPlaceholder)
	if err != nil {
		return db.Agent{}, err
	}
	return queries.UpdateAgentCustomEnv(ctx, db.UpdateAgentCustomEnvParams{
		ID:              a.ID,
		CustomEnv:       envBytes,
		CustomEnvSealed: envSealed,
	})
}

// agentCustomEnv returns the agent's custom_env map, never nil. A malformed
// document decodes to an empty map (logged), matching the pre-encryption
// behaviour; a sealed value that cannot be opened is an error.
func (h *Handler) agentCustomEnv(a db.Agent) (map[string]string, error) {
	return readAgentCustomEnvWith(h.AgentSecrets, a)
}

// agentCustomArgs returns the agent's custom_args list, never nil.
func (h *Handler) agentCustomArgs(a db.Agent) ([]string, error) {
	raw, err := h.AgentSecrets.Read(agentsecret.FieldAgentCustomArgs, a.WorkspaceID, a.CustomArgs, a.CustomArgsSealed)
	if err != nil {
		logAgentSecretReadFailure(agentsecret.FieldAgentCustomArgs, a.ID, err)
		return nil, err
	}
	var out []string
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			slog.Warn("failed to unmarshal agent custom_args", "agent_id", uuidToString(a.ID), "error", err)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// agentMcpConfig returns the agent's mcp_config document, nil when unset.
func (h *Handler) agentMcpConfig(a db.Agent) (json.RawMessage, error) {
	raw, err := h.AgentSecrets.Read(agentsecret.FieldAgentMcpConfig, a.WorkspaceID, a.McpConfig, a.McpConfigSealed)
	if err != nil {
		logAgentSecretReadFailure(agentsecret.FieldAgentMcpConfig, a.ID, err)
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	return json.RawMessage(raw), nil
}

// workspaceMcpServerConfig returns one workspace MCP server entry.
func (h *Handler) workspaceMcpServerConfig(workspaceID, serverID pgtype.UUID, plain, sealed []byte) (json.RawMessage, error) {
	raw, err := h.AgentSecrets.Read(agentsecret.FieldWorkspaceMcpServerConfig, workspaceID, plain, sealed)
	if err != nil {
		logAgentSecretReadFailure(agentsecret.FieldWorkspaceMcpServerConfig, serverID, err)
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// mcpServerTransport opens a stored entry just far enough to name its
// transport; an entry that cannot be opened reports "unknown".
func (h *Handler) mcpServerTransport(workspaceID, serverID pgtype.UUID, plain, sealed []byte) string {
	config, err := h.workspaceMcpServerConfig(workspaceID, serverID, plain, sealed)
	if err != nil {
		return "unknown"
	}
	return mcpTransportOf(config)
}

func (h *Handler) workspaceMcpServerTransport(server db.WorkspaceMcpServer) string {
	return h.mcpServerTransport(server.WorkspaceID, server.ID, server.Config, server.ConfigSealed)
}

func (h *Handler) agentMcpServerTransport(row db.ListAgentMcpServersRow) string {
	return h.mcpServerTransport(row.WorkspaceID, row.ID, row.Config, row.ConfigSealed)
}

// boundMcpServerConfig returns the entry of a workspace MCP server bound to
// agentID, as read for a claim.
func (h *Handler) boundMcpServerConfig(agentID pgtype.UUID, server db.ListEnabledAgentMcpServersRow) (json.RawMessage, error) {
	raw, err := h.AgentSecrets.Read(agentsecret.FieldWorkspaceMcpServerConfig, server.WorkspaceID, server.Config, server.ConfigSealed)
	if err != nil {
		slog.Error("agent secret: cannot open sealed value",
			"field", agentsecret.FieldWorkspaceMcpServerConfig, "agent_id", uuidToString(agentID), "server", server.Name, "error", err)
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// sealAgentCustomEnv returns the (custom_env, custom_env_sealed) pair to store.
func (h *Handler) sealAgentCustomEnv(workspaceID pgtype.UUID, raw []byte) ([]byte, []byte, error) {
	return h.AgentSecrets.Write(agentsecret.FieldAgentCustomEnv, workspaceID, raw, agentEnvPlaceholder)
}

// sealAgentCustomArgs returns the (custom_args, custom_args_sealed) pair.
func (h *Handler) sealAgentCustomArgs(workspaceID pgtype.UUID, raw []byte) ([]byte, []byte, error) {
	return h.AgentSecrets.Write(agentsecret.FieldAgentCustomArgs, workspaceID, raw, agentArgsPlaceholder)
}

// sealAgentMcpConfig returns the (mcp_config, mcp_config_sealed) pair. A nil
// document stores NULL in both.
func (h *Handler) sealAgentMcpConfig(workspaceID pgtype.UUID, raw []byte) ([]byte, []byte, error) {
	return h.AgentSecrets.Write(agentsecret.FieldAgentMcpConfig, workspaceID, raw, nil)
}

// sealWorkspaceMcpServerConfig returns the (config, config_sealed) pair.
func (h *Handler) sealWorkspaceMcpServerConfig(workspaceID pgtype.UUID, raw []byte) ([]byte, []byte, error) {
	return h.AgentSecrets.Write(agentsecret.FieldWorkspaceMcpServerConfig, workspaceID, raw, nil)
}

// taskRuntimeMcpOverlay opens a task's per-run MCP overlay.
func (h *Handler) taskRuntimeMcpOverlay(task db.AgentTaskQueue, workspaceID pgtype.UUID) (json.RawMessage, error) {
	raw, err := h.AgentSecrets.OpenJSON(agentsecret.FieldTaskRuntimeMcpOverlay, workspaceID, task.RuntimeMcpOverlay)
	if err != nil {
		logAgentSecretReadFailure(agentsecret.FieldTaskRuntimeMcpOverlay, task.ID, err)
		return nil, err
	}
	return json.RawMessage(raw), nil
}

func createAgentWithSecrets(ctx context.Context, queries *db.Queries, codec *agentsecret.Codec, params db.CreateAgentParams, customEnv, customArgs, mcpConfig []byte) (db.Agent, error) {
	envPlain, envSealed, err := codec.Write(agentsecret.FieldAgentCustomEnv, params.WorkspaceID, customEnv, agentEnvPlaceholder)
	if err != nil {
		return db.Agent{}, err
	}
	argsPlain, argsSealed, err := codec.Write(agentsecret.FieldAgentCustomArgs, params.WorkspaceID, customArgs, agentArgsPlaceholder)
	if err != nil {
		return db.Agent{}, err
	}
	mcpPlain, mcpSealed, err := codec.Write(agentsecret.FieldAgentMcpConfig, params.WorkspaceID, mcpConfig, nil)
	if err != nil {
		return db.Agent{}, err
	}
	params.CustomEnv, params.CustomEnvSealed = envPlain, envSealed
	params.CustomArgs, params.CustomArgsSealed = argsPlain, argsSealed
	params.McpConfig, params.McpConfigSealed = mcpPlain, mcpSealed
	return queries.CreateAgent(ctx, params)
}

func (h *Handler) agentAuditSecretSnapshots(a db.Agent) (customArgs, mcpConfig string) {
	if args, err := h.AgentSecrets.Read(agentsecret.FieldAgentCustomArgs, a.WorkspaceID, a.CustomArgs, a.CustomArgsSealed); err == nil {
		customArgs = string(args)
	} else {
		logAgentSecretReadFailure(agentsecret.FieldAgentCustomArgs, a.ID, err)
	}
	if mcp, err := h.AgentSecrets.Read(agentsecret.FieldAgentMcpConfig, a.WorkspaceID, a.McpConfig, a.McpConfigSealed); err == nil {
		mcpConfig = string(mcp)
	} else {
		logAgentSecretReadFailure(agentsecret.FieldAgentMcpConfig, a.ID, err)
	}
	return customArgs, mcpConfig
}

func (h *Handler) workspaceMcpServerAuditConfig(s db.WorkspaceMcpServer) (transport, config string) {
	raw, err := h.workspaceMcpServerConfig(s.WorkspaceID, s.ID, s.Config, s.ConfigSealed)
	if err != nil {
		return "unknown", ""
	}
	return mcpTransportOf(raw), string(raw)
}

// agentSecretColumnsAreEmpty reports whether custom_env, custom_args and
// mcp_config hold nothing, sealed or plain. It never opens a sealed value, so a
// sealed field counts as set. Callers that only need "is anything configured"
// use this instead of reading the raw columns.
func agentSecretColumnsAreEmpty(a db.Agent) bool {
	if len(a.CustomEnvSealed) > 0 || len(a.CustomArgsSealed) > 0 || len(a.McpConfigSealed) > 0 {
		return false
	}
	return jsonIsEmpty(a.CustomEnv) && jsonIsEmpty(a.CustomArgs) && jsonIsEmpty(a.McpConfig)
}
