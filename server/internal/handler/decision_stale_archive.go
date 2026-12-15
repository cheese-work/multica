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
	// Delegated counts process asks routed to the leader agent in the last 7 days (CHE-12195).
	Delegated int32 `json:"delegated"`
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
	delegated, err := handler.Queries.CountRecentDecisionDelegations(request.Context(), member.WorkspaceID)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to count delegated decisions")
		return
	}
	writeJSON(writer, http.StatusOK, openDecisionCountsResponse{Active: counts.Active, PausedParked: counts.PausedParked, Total: counts.Total, Delegated: delegated})
}

type archiveStaleRequest struct {
	Scope         string `json:"scope"`           // paused_parked | older_than_days
	OlderThanDays int32  `json:"older_than_days"` // required for older_than_days
	DryRun        bool   `json:"dry_run"`         // count only, cancel nothing: the confirm dialog's preview
	// ExpectedIDs is the card set the dry run returned. A real archive must send it back; if the stale set
	// changed since the preview the request is refused (409) so the caller re-previews. Without it the
	// confirm could cancel cards the user never saw counted.
	ExpectedIDs []string `json:"expected_ids"`
}

type archiveStaleResponse struct {
	Scope     string   `json:"scope"`
	Count     int      `json:"count"`
	Archived  int      `json:"archived"`
	DryRun    bool     `json:"dry_run"`
	Reason    string   `json:"reason"`
	IDs       []string `json:"ids"` // the previewed set; echo it as expected_ids to confirm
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
	if !body.DryRun && body.ExpectedIDs == nil {
		writeError(writer, http.StatusBadRequest, "expected_ids is required: preview first with dry_run")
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
	response := archiveStaleResponse{Scope: body.Scope, Count: len(ids), DryRun: body.DryRun, Reason: reason, IDs: make([]string, 0, len(ids))}
	for _, id := range ids {
		response.IDs = append(response.IDs, uuidToString(id))
	}
	if !body.DryRun && !sameIDSet(response.IDs, body.ExpectedIDs) {
		writeError(writer, http.StatusConflict, "the stale card set changed since the preview; preview again")
		return
	}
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

// sameIDSet reports whether a and b hold the same ids, ignoring order.
func sameIDSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, id := range a {
		seen[id] = true
	}
	for _, id := range b {
		if !seen[id] {
			return false
		}
		delete(seen, id)
	}
	return len(seen) == 0
}
