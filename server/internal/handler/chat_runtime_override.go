package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// ChatEffectiveRuntime is where a chat session's next turn runs: the session's
// /runtime override when set, else the agent's own runtime (CHE-12133).
type ChatEffectiveRuntime struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Host       string `json:"host"`
	Status     string `json:"status"`
	Provider   string `json:"provider"`
	Overridden bool   `json:"overridden"`
}

// hydrateChatSessionRuntime fills RuntimeOverrideID and EffectiveRuntime for a
// page of session responses with one query.
func (h *Handler) hydrateChatSessionRuntime(ctx context.Context, sessions []ChatSessionResponse) error {
	if len(sessions) == 0 {
		return nil
	}
	ids := make([]pgtype.UUID, 0, len(sessions))
	for _, s := range sessions {
		ids = append(ids, parseUUID(s.ID))
	}
	rows, err := h.Queries.ListChatSessionEffectiveRuntimes(ctx, ids)
	if err != nil {
		return err
	}
	byID := make(map[string]db.ListChatSessionEffectiveRuntimesRow, len(rows))
	for _, row := range rows {
		byID[uuidToString(row.ChatSessionID)] = row
	}
	for i := range sessions {
		row, ok := byID[sessions[i].ID]
		if !ok {
			continue
		}
		rt := &ChatEffectiveRuntime{
			ID: uuidToString(row.RuntimeID), Name: row.Name, Host: row.Host,
			Status: row.Status, Provider: row.Provider, Overridden: row.Overridden,
		}
		sessions[i].EffectiveRuntime = rt
		if row.Overridden {
			sessions[i].RuntimeOverrideID = &rt.ID
		}
	}
	return nil
}

type setChatSessionRuntimeRequest struct {
	// RuntimeID is the runtime to move this chat to, or null for the agent's own.
	RuntimeID *string `json:"runtime_id"`
}

// SetChatSessionRuntime handles PATCH /api/chat/sessions/{sessionId}/runtime:
// the /runtime command and the chat header's runtime switcher both land here.
// Only a runtime of the agent's provider the caller may use is accepted, so
// the target host can run the same CLI; the next turn starts fresh there from
// the transcript (the resume pointer names the previous host).
func (h *Handler) SetChatSessionRuntime(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	workspaceID := ctxWorkspaceID(r.Context())
	var req setChatSessionRuntimeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	session, ok := h.gatePublicChatSessionForUser(w, r, userID, workspaceID, chi.URLParam(r, "sessionId"))
	if !ok {
		return
	}
	member, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}
	updated, _, serr := h.switchChatRuntime(r, member, session, req.RuntimeID, workspaceID, userID, false)
	if serr != nil {
		writeJSON(w, serr.status, serr.body)
		return
	}
	responses := []ChatSessionResponse{chatSessionToResponse(updated)}
	if err := h.hydrateChatSessionRuntime(r.Context(), responses); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load chat runtime")
		return
	}
	writeJSON(w, http.StatusOK, responses[0])
}

// compatibleRuntimeNames lists the runtimes a chat of this provider can move to.
func (h *Handler) compatibleRuntimeNames(ctx context.Context, workspaceID pgtype.UUID, provider string) ([]string, error) {
	runtimes, err := h.Queries.ListAgentRuntimes(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, rt := range runtimes {
		if rt.Provider == provider {
			names = append(names, rt.Name)
		}
	}
	return names, nil
}

// announceChatRuntimeSwitch posts the inline divider the transcript shows.
func (h *Handler) announceChatRuntimeSwitch(r *http.Request, session db.ChatSession, workspaceID, userID string, target db.AgentRuntime, overridden bool) {
	content := "Switched runtime to " + runtimeDisplayName(target)
	if !overridden {
		content = "Runtime reset to the agent default: " + runtimeDisplayName(target)
	}
	msg, err := h.Queries.CreateChatMessage(r.Context(), db.CreateChatMessageParams{
		ID: dbid.NewV7(), ChatSessionID: session.ID, Role: "assistant", Content: content,
		MessageKind: pgtype.Text{String: protocol.ChatMessageKindCompactNotice, Valid: true},
	})
	if err != nil {
		return // the switch itself is stored; a missing divider is cosmetic
	}
	sessionID := uuidToString(session.ID)
	h.publishChat(protocol.EventChatMessage, workspaceID, "member", userID, sessionID, protocol.ChatMessagePayload{
		ChatSessionID: sessionID, MessageID: uuidToString(msg.ID), Role: "assistant", Content: content,
		CreatedAt: timestampToString(msg.CreatedAt), MessageKind: protocol.ChatMessageKindCompactNotice,
	})
}

func runtimeDisplayName(rt db.AgentRuntime) string {
	name := rt.Name
	if rt.CustomName.Valid && rt.CustomName.String != "" {
		name = rt.CustomName.String
	}
	return name
}

type chatRuntimeSwitchError struct {
	status int
	body   map[string]any
}

func switchErr(status int, msg string) *chatRuntimeSwitchError {
	return &chatRuntimeSwitchError{status: status, body: map[string]any{"error": msg}}
}

// switchChatRuntime validates and stores a session's runtime override: nil (or
// the agent's own runtime) clears it. It is the one path under both the PATCH
// endpoint and the /runtime command.
func (h *Handler) switchChatRuntime(r *http.Request, member db.Member, session db.ChatSession, runtimeID *string, workspaceID, userID string, quiet bool) (db.ChatSession, db.AgentRuntime, *chatRuntimeSwitchError) {
	ctx := r.Context()
	agent, err := h.Queries.GetAgent(ctx, session.AgentID)
	if err != nil || !agent.RuntimeID.Valid {
		return session, db.AgentRuntime{}, switchErr(http.StatusConflict, "chat agent has no runtime")
	}
	home, err := h.Queries.GetAgentRuntime(ctx, agent.RuntimeID)
	if err != nil {
		return session, db.AgentRuntime{}, switchErr(http.StatusInternalServerError, "failed to load the agent runtime")
	}
	override := pgtype.UUID{}
	target := home
	if runtimeID != nil {
		id, err := util.ParseUUID(*runtimeID)
		if err != nil {
			return session, home, switchErr(http.StatusBadRequest, "invalid runtime_id")
		}
		rt, err := h.Queries.GetAgentRuntime(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && rt.WorkspaceID != session.WorkspaceID) {
			return session, home, switchErr(http.StatusNotFound, "runtime not found")
		}
		if err != nil {
			return session, home, switchErr(http.StatusInternalServerError, "failed to load the runtime")
		}
		if rt.Provider != home.Provider {
			names, _ := h.compatibleRuntimeNames(ctx, session.WorkspaceID, home.Provider)
			return session, home, &chatRuntimeSwitchError{status: http.StatusBadRequest, body: map[string]any{
				"error":               "runtime provider " + rt.Provider + " does not match the agent's provider " + home.Provider,
				"code":                "runtime_provider_mismatch",
				"compatible_runtimes": names,
			}}
		}
		if !h.canUseRuntimeForAgent(r, member, rt) {
			return session, home, switchErr(http.StatusForbidden, "you cannot use this runtime")
		}
		target = rt
		// Moving back onto the agent's own runtime is a reset, not an override.
		if rt.ID != home.ID {
			override = rt.ID
		}
	}
	// A queued, running or deferred turn is already bound to the runtime it was
	// enqueued for, and the claim fence only admits the session's current
	// override. Switching under it would strand that turn, so wait for it.
	// The busy check and the update run under the enqueue lock, so a send that
	// enqueues concurrently either lands first (and the switch is refused) or
	// waits and then reads the new override.
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return session, home, switchErr(http.StatusInternalServerError, "failed to start the runtime switch")
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	locked, err := qtx.LockChatSessionForEnqueue(ctx, session.ID)
	if err != nil {
		return session, home, switchErr(http.StatusNotFound, "chat session not found")
	}
	if override != locked.RuntimeOverrideID {
		busy, err := qtx.HasActiveChatTaskForSession(ctx, session.ID)
		if err != nil {
			return session, home, switchErr(http.StatusInternalServerError, "failed to check the chat's active turn")
		}
		if busy {
			return session, home, &chatRuntimeSwitchError{status: http.StatusConflict, body: map[string]any{
				"error": "a turn is still in flight for this chat. Cancel the queued turn, then switch.",
				"code":  "chat_runtime_switch_busy",
			}}
		}
	}
	updated, err := qtx.SetChatSessionRuntimeOverride(ctx, db.SetChatSessionRuntimeOverrideParams{ID: session.ID, RuntimeOverrideID: override})
	if err != nil {
		return session, home, switchErr(http.StatusInternalServerError, "failed to set the chat runtime")
	}
	if err := tx.Commit(ctx); err != nil {
		return session, home, switchErr(http.StatusInternalServerError, "failed to set the chat runtime")
	}
	if !quiet && updated.RuntimeOverrideID != session.RuntimeOverrideID {
		h.announceChatRuntimeSwitch(r, updated, workspaceID, userID, target, override.Valid)
	}
	return updated, target, nil
}

// clearChatRuntimeOverrides nulls chat_session.runtime_override_id for deleted
// runtimes. It runs AFTER the runtime delete transaction commits and never
// inside it: the column has no FK, and clearing under the agent_runtime FOR
// UPDATE lock would add the reverse edge agent_runtime -> chat_session to a
// chat send's chat_session -> agent_runtime order (MUL-9501). A failure is
// logged, not surfaced: the runtime is already gone and a dangling override
// falls back to the agent's runtime on read and on enqueue.
func (h *Handler) clearChatRuntimeOverrides(ctx context.Context, runtimeIDs ...pgtype.UUID) {
	if len(runtimeIDs) == 0 {
		return
	}
	if err := h.Queries.ClearChatSessionRuntimeOverrides(ctx, runtimeIDs); err != nil {
		slog.Warn("clear chat runtime overrides after runtime delete failed", "error", err)
	}
}
