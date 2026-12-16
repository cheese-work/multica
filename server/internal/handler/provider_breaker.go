package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/service"
)

func validateProviderHoldSetting(value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = service.ProviderHoldSecondsFromSettings(raw)
	return err
}

type providerBreakerResponse struct {
	// Provider is the breaker key: the vendor, or "<vendor>@<route>" for a
	// route-scoped breaker (CHE-12422). It is what reset takes.
	Provider string `json:"provider"`
	// BaseProvider is the vendor part of Provider; Route is the route part,
	// "" for an unscoped breaker.
	BaseProvider  string   `json:"base_provider"`
	Route         string   `json:"route"`
	State         string   `json:"state"`
	OpenReason    string   `json:"open_reason"`
	FailureCount  int      `json:"failure_count"`
	OpenedAt      *string  `json:"opened_at"`
	NextProbeAt   *string  `json:"next_probe_at"`
	LastSuccessAt *string  `json:"last_success_at"`
	LastProbeAt   *string  `json:"last_probe_at"`
	ProbeMode     string   `json:"probe_mode"`
	CanaryTaskID  *string  `json:"canary_task_id"`
	TripEvidence  []string `json:"trip_evidence"`
}

func newProviderBreakerResponse(key, state string, evidence []string) providerBreakerResponse {
	base, route := service.SplitBreakerKey(key)
	return providerBreakerResponse{Provider: key, BaseProvider: base, Route: route, State: state, TripEvidence: evidence}
}

// ListProviderBreakers returns every provider breaker of the workspace.
func (h *Handler) ListProviderBreakers(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	rows, err := h.Queries.ListProviderBreakers(r.Context(), parseUUID(workspaceID))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list provider breakers")
		return
	}
	agents, err := h.Queries.ListAllAgentsAnyKind(r.Context(), parseUUID(workspaceID))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list provider breakers")
		return
	}
	out := make([]providerBreakerResponse, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.Provider == "unknown" {
			continue
		}
		seen[row.Provider] = true
		evidence := make([]string, 0, len(row.TripEvidence))
		// A closed breaker keeps its last trip evidence; it is history, not a current failure count.
		if row.State != "closed" {
			for _, id := range row.TripEvidence {
				evidence = append(evidence, uuidToString(id))
			}
		}
		item := newProviderBreakerResponse(row.Provider, row.State, evidence)
		item.FailureCount = len(evidence)
		if row.State != "closed" {
			item.OpenReason = "repeated provider 5xx failures"
		}
		if row.OpenedAt.Valid {
			s := timestampToString(row.OpenedAt)
			item.OpenedAt = &s
		}
		if row.NextProbeAt.Valid {
			s := timestampToString(row.NextProbeAt)
			item.NextProbeAt = &s
		}
		if row.LastSuccessAt.Valid {
			s := timestampToString(row.LastSuccessAt)
			item.LastSuccessAt = &s
		}
		if row.LastProbeAt.Valid {
			s := timestampToString(row.LastProbeAt)
			item.LastProbeAt = &s
		}
		if row.ProbeMode.Valid {
			item.ProbeMode = row.ProbeMode.String
		}
		if row.CanaryTaskID.Valid {
			s := uuidToString(row.CanaryTaskID)
			item.CanaryTaskID = &s
		}
		out = append(out, item)
	}
	for _, agent := range agents {
		if agent.ArchivedAt.Valid || !agent.Model.Valid {
			continue
		}
		provider, ok := service.AgentBreakerKey(agent)
		if !ok || provider == "unknown" || seen[provider] {
			continue
		}
		seen[provider] = true
		out = append(out, newProviderBreakerResponse(provider, "closed", []string{}))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	writeJSON(w, http.StatusOK, map[string]any{"breakers": out})
}

// ResetProviderBreaker force-closes a breaker. Owner/admin only; the reset and its audit row commit together.
func (h *Handler) ResetProviderBreaker(w http.ResponseWriter, r *http.Request) {
	// Human only whatever the task write-scope mode is: a machine credential bound to an admin must not reset.
	if isMachineCredentialActor(r) {
		writeError(w, http.StatusForbidden, "this endpoint is only available to human actors")
		return
	}
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin"); !ok {
		return
	}
	provider := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "provider")))
	if provider == "" {
		writeError(w, http.StatusBadRequest, "provider is required")
		return
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reset provider breaker")
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	qtx := h.Queries.WithTx(tx)
	previous, found, err := service.ResetProviderBreaker(ctx, qtx, parseUUID(workspaceID), provider, parseUUID(requestUserID(r)))
	if err != nil {
		slog.Error("provider breaker reset failed", "workspace_id", workspaceID, "provider", provider, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to reset provider breaker")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "provider breaker not found")
		return
	}
	if err := h.writeAudit(ctx, qtx, r, auditInput{
		Kind:        "workspace.provider_breaker.reset",
		WorkspaceID: parseUUID(workspaceID),
		TargetID:    parseUUID(workspaceID),
		Before:      map[string]any{"state": previous},
		After:       map[string]any{"provider": provider, "state": "closed"},
	}); err != nil {
		writeAuditFailure(w, r, err, "workspace.provider_breaker.reset")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reset provider breaker")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"provider": provider, "previous_state": previous, "state": "closed"})
}
