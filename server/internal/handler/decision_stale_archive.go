package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// openDecisionScope validates the ?scope= filter of the open-decisions list. Empty means "active": the
// badge and default list hide cards of paused/cancelled/completed projects and Readiness=parked issues
// (CHE-12043). "paused_parked" shows only those; "all" shows both. No data is dropped by any scope.
func openDecisionScope(writer http.ResponseWriter, raw string) (pgtype.Text, bool) {
	switch raw {
	case "":
		return pgtype.Text{String: "active", Valid: true}, true
	case "active", "paused_parked", "all":
		return pgtype.Text{String: raw, Valid: true}, true
	}
	writeError(writer, http.StatusBadRequest, "scope must be active, paused_parked or all")
	return pgtype.Text{}, false
}

type openDecisionCountsResponse struct {
	Active       int32 `json:"active"`
	PausedParked int32 `json:"paused_parked"`
	Total        int32 `json:"total"`
}

// CountOpenDecisions returns the tab counts of the open-decisions list.
func (handler *Handler) CountOpenDecisions(writer http.ResponseWriter, request *http.Request) {
	member, ok := handler.requireWorkspaceMember(writer, request, ctxWorkspaceID(request.Context()), "workspace not found")
	if !ok {
		return
	}
	counts, err := handler.Queries.CountOpenDecisionRequestsByScope(request.Context(), db.CountOpenDecisionRequestsByScopeParams{WorkspaceID: member.WorkspaceID, HumanUserID: member.UserID})
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to count open decision requests")
		return
	}
	writeJSON(writer, http.StatusOK, openDecisionCountsResponse{Active: counts.Active, PausedParked: counts.PausedParked, Total: counts.Total})
}

type archiveStaleRequest struct {
	Scope         string `json:"scope"`           // paused_parked | older_than_days
	OlderThanDays int32  `json:"older_than_days"` // required for older_than_days
	DryRun        bool   `json:"dry_run"`         // count only, cancel nothing: the confirm dialog's preview
}

type archiveStaleResponse struct {
	Scope     string   `json:"scope"`
	Count     int      `json:"count"`
	Archived  int      `json:"archived"`
	DryRun    bool     `json:"dry_run"`
	Reason    string   `json:"reason"`
	FailedIDs []string `json:"failed_ids,omitempty"`
}

// ArchiveStaleDecisions cancels the caller's own stale open cards with reason stale_archived and an audit
// note on each. Owner or admin only. A dry run returns the count the confirm dialog shows.
func (handler *Handler) ArchiveStaleDecisions(writer http.ResponseWriter, request *http.Request) {
	member, ok := handler.requireWorkspaceRole(writer, request, ctxWorkspaceID(request.Context()), "workspace not found", "owner", "admin")
	if !ok {
		return
	}
	var body archiveStaleRequest
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		writeError(writer, http.StatusBadRequest, "invalid request body")
		return
	}
	switch body.Scope {
	case "paused_parked":
	case "older_than_days":
		if body.OlderThanDays < 1 {
			writeError(writer, http.StatusBadRequest, "older_than_days must be at least 1")
			return
		}
	default:
		writeError(writer, http.StatusBadRequest, "scope must be paused_parked or older_than_days")
		return
	}
	ctx := request.Context()
	ids, err := handler.Queries.ListStaleOpenDecisionRequestIDs(ctx, db.ListStaleOpenDecisionRequestIDsParams{WorkspaceID: member.WorkspaceID, HumanUserID: member.UserID, Scope: body.Scope, OlderThanDays: body.OlderThanDays})
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to list stale decision requests")
		return
	}
	reason := "Archived as stale (" + body.Scope + ")"
	if body.Scope == "older_than_days" {
		reason = fmt.Sprintf("Archived as stale (open for %d days or more)", body.OlderThanDays)
	}
	response := archiveStaleResponse{Scope: body.Scope, Count: len(ids), DryRun: body.DryRun, Reason: reason}
	if !body.DryRun {
		for _, id := range ids {
			if _, err := handler.cancelDecisionLifecycle(ctx, member.WorkspaceID, id, "stale_archived", member.UserID, reason); err != nil {
				response.FailedIDs = append(response.FailedIDs, strings.TrimSpace(uuidToString(id)))
				continue
			}
			response.Archived++
		}
	}
	writeJSON(writer, http.StatusOK, response)
}
