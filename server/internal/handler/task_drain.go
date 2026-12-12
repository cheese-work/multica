package handler

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/multica-ai/multica/server/internal/logger"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"log/slog"
)

// Scoped graceful stop (CHE-12569). One request asks the running, steerable
// turns inside a scope to wind down: the same system notice a machine drain
// sends, without cancelling anything. Hard cancel (CancelAgentTasks,
// CancelTaskByUser) is untouched; a drained turn can still be cancelled.

const maxDrainIssueIDs = 100

type drainTasksRequest struct {
	// Exactly one scope: an agent, a list of issues, or the whole workspace.
	AgentID  string   `json:"agent_id"`
	IssueIDs []string `json:"issue_ids"`
	All      bool     `json:"all"`
}

type drainTasksResponse struct {
	// Steered is the number of running turns that received the notice now.
	// A repeat request reports 0 for turns already steered.
	Steered int      `json:"steered"`
	TaskIDs []string `json:"task_ids"`
}

func (h *Handler) DrainTasks(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireUserID(w, r); !ok {
		return
	}
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	var req drainTasksRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	scopes := 0
	if strings.TrimSpace(req.AgentID) != "" {
		scopes++
	}
	if len(req.IssueIDs) > 0 {
		scopes++
	}
	if req.All {
		scopes++
	}
	if scopes != 1 {
		writeError(w, http.StatusBadRequest, "set exactly one of agent_id, issue_ids or all")
		return
	}
	if len(req.IssueIDs) > maxDrainIssueIDs {
		writeError(w, http.StatusBadRequest, "too many issue_ids")
		return
	}

	params := db.SteerRunningTasksOnMachineParams{Kind: gracefulStopKindUser, WorkspaceID: wsUUID}
	audit := map[string]any{"scope": "workspace"}
	switch {
	case req.All:
		// A workspace-wide drain reaches other people's agents: owner/admin only.
		if _, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin"); !ok {
			return
		}
	case strings.TrimSpace(req.AgentID) != "":
		agent, ok := h.loadAgentForUser(w, r, strings.TrimSpace(req.AgentID))
		if !ok || !h.canManageAgent(w, r, agent) {
			return
		}
		params.AgentID = agent.ID
		audit = map[string]any{"scope": "agent"}
	default:
		seen := map[string]bool{}
		for _, raw := range req.IssueIDs {
			issue, ok := h.loadIssueForUser(w, r, strings.TrimSpace(raw))
			if !ok {
				return
			}
			if id := uuidToString(issue.ID); !seen[id] {
				seen[id] = true
				params.IssueIds = append(params.IssueIds, issue.ID)
			}
		}
		audit = map[string]any{"scope": "issues"}
	}

	grace := gracefulStopGrace()
	if grace == 0 {
		// Rollback switch (MULTICA_GRACEFUL_STOP_GRACE=0s): steering is off.
		writeJSON(w, http.StatusOK, drainTasksResponse{TaskIDs: []string{}})
		return
	}
	params.Content = gracefulStopMessage("a workspace member asked for a graceful stop", grace)

	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to drain tasks")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	rows, err := qtx.SteerRunningTasksOnMachine(r.Context(), params)
	if err != nil {
		slog.Warn("drain tasks failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to drain tasks")
		return
	}
	audit["steered"] = len(rows)
	if err := h.writeAudit(r.Context(), qtx, r, auditInput{
		Kind: "workspace.tasks.graceful_stop", WorkspaceID: wsUUID, TargetID: wsUUID,
		Before: map[string]any{"steered": 0}, After: audit,
	}); err != nil {
		writeAuditFailure(w, r, err, "workspace.tasks.graceful_stop")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to drain tasks")
		return
	}

	resp := drainTasksResponse{Steered: len(rows), TaskIDs: make([]string, 0, len(rows))}
	for _, row := range rows {
		resp.TaskIDs = append(resp.TaskIDs, uuidToString(row.TaskID))
		if h.DaemonTaskSupplement != nil {
			h.DaemonTaskSupplement.NotifyTaskSupplementAvailable(uuidToString(row.RuntimeID), uuidToString(row.TaskID))
		}
	}
	slog.Info("tasks drained", append(logger.RequestAttrs(r), "steered", len(rows))...)
	writeJSON(w, http.StatusOK, resp)
}
