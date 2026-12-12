package handler

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	defaultLoadSmoothingRollupHours = 48
	maxLoadSmoothingRollupHours     = 720
)

type loadSmoothingRollupResponse struct {
	WorkspaceID            string `json:"workspace_id"`
	HourUTC                string `json:"hour_utc"`
	Lab                    string `json:"lab"`
	TotalTokens            int64  `json:"total_tokens"`
	NonCacheTokens         int64  `json:"non_cache_tokens"`
	MaxTrailing60mTotal    int64  `json:"max_trailing_60m_total"`
	MaxTrailing60mNonCache int64  `json:"max_trailing_60m_non_cache"`
	WouldDefer             int64  `json:"would_defer"`
	Deferred               int64  `json:"deferred"`
	WouldFill              int64  `json:"would_fill"`
	InBand                 int64  `json:"in_band"`
	ProtectedBypass        int64  `json:"protected_bypass"`
	UpdatedAt              string `json:"updated_at"`
}

// ListLoadSmoothingRollups returns hourly per-lab load-smoothing rollups for a
// workspace ordered by hour_utc DESC, lab ASC.
func (h *Handler) ListLoadSmoothingRollups(w http.ResponseWriter, r *http.Request) {
	workspaceID := workspaceIDFromURL(r, "id")
	if workspaceID == "" {
		workspaceID = h.resolveWorkspaceID(r)
	}
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}

	hours := defaultLoadSmoothingRollupHours
	if raw := r.URL.Query().Get("hours"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxLoadSmoothingRollupHours {
			writeError(w, http.StatusBadRequest, "hours must be between 1 and 720")
			return
		}
		hours = parsed
	}

	since := time.Now().UTC().Add(-time.Duration(hours) * time.Hour).Truncate(time.Hour)
	rows, err := h.Queries.ListLoadSmoothingRollups(r.Context(), db.ListLoadSmoothingRollupsParams{
		WorkspaceID: parseUUID(workspaceID),
		Since:       pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		slog.Error("list load smoothing rollups failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list load smoothing rollups")
		return
	}

	out := make([]loadSmoothingRollupResponse, 0, len(rows))
	for _, row := range rows {
		out = append(out, loadSmoothingRollupResponse{
			WorkspaceID:            uuidToString(row.WorkspaceID),
			HourUTC:                timestampToString(row.HourUtc),
			Lab:                    row.Lab,
			TotalTokens:            row.TotalTokens,
			NonCacheTokens:         row.NonCacheTokens,
			MaxTrailing60mTotal:    row.MaxTrailing60mTotal,
			MaxTrailing60mNonCache: row.MaxTrailing60mNonCache,
			WouldDefer:             row.WouldDefer,
			Deferred:               row.Deferred,
			WouldFill:              row.WouldFill,
			InBand:                 row.InBand,
			ProtectedBypass:        row.ProtectedBypass,
			UpdatedAt:              timestampToString(row.UpdatedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hours":   hours,
		"rollups": out,
	})
}
