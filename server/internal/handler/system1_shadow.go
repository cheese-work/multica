package handler

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type system1ClassReport struct {
	Class          string  `json:"class"`
	Decided        int64   `json:"decided"`
	Predicted      int64   `json:"predicted"`
	Agreed         int64   `json:"agreed"`
	Coverage       float64 `json:"coverage"`
	Precision      float64 `json:"precision"`
	OtherDecided   int64   `json:"other_decided"`
	OtherPredicted int64   `json:"other_predicted"`
	OtherAgreed    int64   `json:"other_agreed"`
	OtherPrecision float64 `json:"other_precision"`
	Reversed       int64   `json:"reversed"`
	MedianAnswerMs float64 `json:"median_answer_ms"`
}

func ratio(part, whole int64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) / float64(whole)
}

func system1Classes(rows []db.System1ReportByClassRow) ([]system1ClassReport, int64) {
	classes, total := []system1ClassReport{}, int64(0)
	for _, row := range rows {
		total += row.Decided
		classes = append(classes, system1ClassReport{
			Class: row.Class, Decided: row.Decided, Predicted: row.Predicted, Agreed: row.Agreed,
			Coverage: ratio(row.Predicted, row.Decided), Precision: ratio(row.Agreed, row.Predicted),
			OtherDecided: row.OtherDecided, OtherPredicted: row.OtherPredicted, OtherAgreed: row.OtherAgreed,
			OtherPrecision: ratio(row.OtherAgreed, row.OtherPredicted), Reversed: row.Reversed, MedianAnswerMs: row.MedianAnswerMs,
		})
	}
	return classes, total
}

// system1ReportWindow reads the optional RFC 3339 since/until. The default is
// the 24 hours before until, and until defaults to now.
func system1ReportWindow(r *http.Request, now time.Time) (since, until time.Time, err error) {
	parse := func(name string) (time.Time, bool, error) {
		raw := r.URL.Query().Get(name)
		if raw == "" {
			return time.Time{}, false, nil
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("%s must be RFC 3339", name)
		}
		return t, true, nil
	}
	until, hasUntil, err := parse("until")
	if err != nil {
		return since, until, err
	}
	if !hasUntil {
		until = now
	}
	since, hasSince, err := parse("since")
	if err != nil {
		return since, until, err
	}
	if !hasSince {
		since = until.Add(-24 * time.Hour)
	}
	if since.After(until) {
		return since, until, errors.New("since must not be after until")
	}
	return since, until, nil
}

// GetSystem1Report answers precision and coverage of the shadow predictions by
// class: decision and routing over all time, route over the since/until window
// (default: the last 24 hours). ready turns true at 100 decided.
func (h *Handler) GetSystem1Report(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	since, until, err := system1ReportWindow(r, time.Now())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, workspace := r.Context(), parseUUID(workspaceID)
	out := map[string]any{}
	for _, kind := range []string{"decision", "routing"} {
		rows, err := h.Queries.System1ReportByClass(ctx, db.System1ReportByClassParams{WorkspaceID: workspace, Kind: kind})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to build report")
			return
		}
		classes, total := system1Classes(rows)
		out[kind] = map[string]any{"decided": total, "ready": total >= 100, "classes": classes}
	}

	window := pgtype.Timestamptz{Time: since, Valid: true}
	windowEnd := pgtype.Timestamptz{Time: until, Valid: true}
	rows, err := h.Queries.System1ReportByClass(ctx, db.System1ReportByClassParams{WorkspaceID: workspace, Kind: "route", Since: window, Until: windowEnd})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build report")
		return
	}
	events, err := h.Queries.System1RouteWindowReport(ctx, db.System1RouteWindowReportParams{WorkspaceID: workspace, Since: window, Until: windowEnd})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build report")
		return
	}
	classes, total := system1Classes(rows)
	out["route"] = map[string]any{
		"window":         map[string]string{"since": since.Format(time.RFC3339Nano), "until": until.Format(time.RFC3339Nano)},
		"eligible_exits": events.EligibleExits, "matched_labels": events.MatchedLabels,
		"label_coverage":    ratio(events.MatchedLabels, events.EligibleExits),
		"via_route_share":   ratio(events.ViaRouteLabels, events.MatchedLabels),
		"duplicate_labels":  events.DuplicateLabels,
		"labels_total":      events.LabelsTotal,
		"owner_only_labels": events.OwnerOnlyLabels, "non_routing_labels": events.NonRoutingLabels,
		"overridden": events.Overridden, "override_rate": ratio(events.Overridden, events.LabelsTotal),
		"decided": total, "ready": total >= 100, "classes": classes,
	}
	writeJSON(w, http.StatusOK, out)
}
