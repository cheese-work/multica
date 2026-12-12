package handler

import (
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// parseRuntimeCommand reports whether a DM message is the /runtime command and
// returns its argument, with the same single-line, exact-first-word rule as
// /preset.
func parseRuntimeCommand(content string) (arg string, ok bool) {
	content = strings.TrimSpace(content)
	if strings.Contains(content, "\n") {
		return "", false
	}
	words := strings.Fields(content)
	if len(words) == 0 || words[0] != "/runtime" {
		return "", false
	}
	return strings.Join(words[1:], " "), true
}

// runRuntimeCommand answers /runtime in the DM (CHE-12133): no argument lists
// the compatible runtimes, `reset` / `default` hands the choice back to the
// agent's runtime, any other text is a case-insensitive substring of a runtime
// name or host. One online match switches; several or none list the choices.
// Nothing here knows a host name: matching is against the workspace's live
// runtimes only.
func (h *Handler) runRuntimeCommand(w http.ResponseWriter, r *http.Request, session db.ChatSession, agent db.Agent, workspaceID, userID, arg string) {
	ctx := r.Context()
	member, ok := h.workspaceMember(w, r, workspaceID)
	if !ok {
		return
	}
	var home db.AgentRuntime
	if agent.RuntimeID.Valid {
		home, _ = h.Queries.GetAgentRuntime(ctx, agent.RuntimeID)
	}
	all, err := h.Queries.ListAgentRuntimes(ctx, session.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list runtimes")
		return
	}
	var usable []db.AgentRuntime
	for _, rt := range all {
		if rt.Provider == home.Provider && h.canUseRuntimeForAgent(r, member, rt) {
			usable = append(usable, rt)
		}
	}
	list := func(rts []db.AgentRuntime) string {
		parts := make([]string, 0, len(rts))
		for _, rt := range rts {
			parts = append(parts, runtimeDisplayName(rt)+" ("+rt.Status+")")
		}
		return strings.Join(parts, ", ")
	}

	var reply string
	query := strings.ToLower(arg)
	switch {
	case query == "":
		cur := home
		if session.RuntimeOverrideID.Valid {
			for _, rt := range usable {
				if rt.ID == session.RuntimeOverrideID {
					cur = rt
				}
			}
		}
		reply = "Runtime for this chat: " + runtimeDisplayName(cur) + ". Choices: " + list(usable) + ". Use /runtime <name> or /runtime reset."
	case query == "reset" || query == "default":
		_, target, serr := h.switchChatRuntime(r, member, session, nil, workspaceID, userID, true)
		if serr != nil {
			writeJSON(w, serr.status, serr.body)
			return
		}
		reply = "Runtime reset to the agent default: " + runtimeDisplayName(target)
	default:
		var matches []db.AgentRuntime
		for _, rt := range usable {
			if strings.Contains(strings.ToLower(runtimeDisplayName(rt)+" "+rt.Name+" "+rt.DeviceInfo), query) {
				matches = append(matches, rt)
			}
		}
		switch {
		case len(matches) == 0:
			reply = "No runtime matches \"" + arg + "\". Choices: " + list(usable) + "."
		case len(matches) > 1:
			reply = "\"" + arg + "\" matches several runtimes: " + list(matches) + ". Be more specific."
		case matches[0].Status != "online":
			reply = "Runtime " + runtimeDisplayName(matches[0]) + " is offline — pick an online runtime or use /runtime reset."
		default:
			id := uuidToString(matches[0].ID)
			_, target, serr := h.switchChatRuntime(r, member, session, &id, workspaceID, userID, true)
			if serr != nil {
				writeJSON(w, serr.status, serr.body)
				return
			}
			reply = "Switched runtime to " + runtimeDisplayName(target)
		}
	}
	h.finishRuntimeCommand(w, r, session, workspaceID, userID, reply)
}

// finishRuntimeCommand posts the command's reply as an inline divider note.
func (h *Handler) finishRuntimeCommand(w http.ResponseWriter, r *http.Request, session db.ChatSession, workspaceID, userID, reply string) {
	msg, err := h.Queries.CreateChatMessage(r.Context(), db.CreateChatMessageParams{
		ID: dbid.NewV7(), ChatSessionID: session.ID, Role: "assistant", Content: reply,
		MessageKind: pgtype.Text{String: protocol.ChatMessageKindCompactNotice, Valid: true},
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to write the reply")
		return
	}
	sessionID := uuidToString(session.ID)
	h.publishChat(protocol.EventChatMessage, workspaceID, "member", userID, sessionID, protocol.ChatMessagePayload{
		ChatSessionID: sessionID, MessageID: uuidToString(msg.ID), Role: "assistant", Content: reply,
		CreatedAt: timestampToString(msg.CreatedAt), MessageKind: protocol.ChatMessageKindCompactNotice,
	})
	writeJSON(w, http.StatusCreated, SendChatMessageResponse{MessageID: uuidToString(msg.ID), CreatedAt: timestampToString(msg.CreatedAt)})
}
