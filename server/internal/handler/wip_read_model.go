package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// WIP read model (CHE-13096, CHE-12905 PR 3 server half). The per-owner cap of
// CHE-12943 and the stale-WIP sweep of CHE-12944 act on the server; the web has
// to show what they did and let a person undo a park. Everything here is a
// read of state those two already write:
//
//	issue.wip                 stamp, hold and parked marker of an issue
//	agent.wip                 an owner's slots in use and the workspace limit
//	GET /api/issues?wip_owner the issues holding one owner's slots
//	POST /api/issues/{id}/wip/resume
//	PATCH workspace wip_cap / wip_decay
//
// The `wip` object is absent from a rendering that did not load it (the
// realtime payloads, grouped and table rows): absent means "not loaded", never
// "not started". Clients refetch the detail on issue:updated.

// The parked mark is read from the wip_parked activity row the stale-WIP sweep
// writes when it parks an issue (CHE-12944), by name in SQL, so this read model
// does not depend on the sweep being merged: until it is, no issue is parked.
const (
	wipNotParkedCode        = "not_parked"
	wipResumeFallbackStatus = "in_progress"
)

// IssueWIPHold is the hold a full cap put on an unstarted issue's queued run.
// Limit and InFlight are the cap's numbers when the hold was stamped; the
// owner's live count is on the agent.
type IssueWIPHold struct {
	Reason   string  `json:"reason"`
	Scope    string  `json:"scope"`
	Since    string  `json:"since"`
	Limit    *int    `json:"limit,omitempty"`
	InFlight *int64  `json:"in_flight,omitempty"`
	TaskID   string  `json:"task_id"`
	OwnerID  *string `json:"owner_id"`
}

// IssueWIPParked marks an issue the stale-WIP sweep moved back to backlog.
type IssueWIPParked struct {
	ParkedAt   string   `json:"parked_at"`
	From       string   `json:"from"`
	IdleSince  *string  `json:"idle_since"`
	TTLHours   *float64 `json:"ttl_hours"`
	OwnerID    *string  `json:"owner_id"`
	ActivityID string   `json:"activity_id"`
}

// IssueWIPResponse is the `wip` object of an issue.
type IssueWIPResponse struct {
	StartedAt *string         `json:"started_at"`
	OwnerID   *string         `json:"owner_id"`
	Hold      *IssueWIPHold   `json:"hold"`
	Parked    *IssueWIPParked `json:"parked"`
}

// AgentWIPResponse is an owner's WIP slots in use against the workspace limit.
// Limit 0 means the cap is off; Count is still reported.
type AgentWIPResponse struct {
	Count   int64 `json:"count"`
	Limit   int   `json:"limit"`
	Enabled bool  `json:"enabled"`
}

// fillIssueWIP loads the `wip` object of every response in one pass over the
// workspace. On a read failure it leaves `wip` absent: "not loaded" is the
// honest answer, "not started" is not.
func (h *Handler) fillIssueWIP(ctx context.Context, workspaceID pgtype.UUID, issues ...*IssueResponse) {
	if len(issues) == 0 {
		return
	}
	ids := make([]pgtype.UUID, 0, len(issues))
	for _, issue := range issues {
		if id, err := parseUUIDStrict(issue.ID); err == nil {
			ids = append(ids, id)
		}
	}
	stamps, err := h.Queries.ListWIPStampsByIssue(ctx, db.ListWIPStampsByIssueParams{IssueIds: ids, WorkspaceID: workspaceID})
	if err != nil {
		slog.Warn("wip read model: load stamps failed", "error", err)
		return
	}
	holds, err := h.Queries.ListWIPHoldsByIssue(ctx, db.ListWIPHoldsByIssueParams{IssueIds: ids, WorkspaceID: workspaceID})
	if err != nil {
		slog.Warn("wip read model: load holds failed", "error", err)
		return
	}
	parked, err := h.Queries.ListWIPParkedByIssue(ctx, db.ListWIPParkedByIssueParams{IssueIds: ids, WorkspaceID: workspaceID})
	if err != nil {
		slog.Warn("wip read model: load parked marks failed", "error", err)
		return
	}
	byID := make(map[string]*IssueWIPResponse, len(stamps))
	for _, s := range stamps {
		byID[uuidToString(s.ID)] = &IssueWIPResponse{StartedAt: timestampToPtr(s.WipStartedAt), OwnerID: uuidToPtr(s.WipOwnerID)}
	}
	for _, row := range holds {
		if state := byID[uuidToString(row.IssueID)]; state != nil {
			state.Hold = wipHoldFromRow(row)
		}
	}
	for _, row := range parked {
		if state := byID[uuidToString(row.IssueID)]; state != nil {
			state.Parked = wipParkedFromRow(row)
		}
	}
	for _, issue := range issues {
		if state := byID[issue.ID]; state != nil {
			issue.WIP = state
		}
	}
}

func wipHoldFromRow(row db.ListWIPHoldsByIssueRow) *IssueWIPHold {
	raw, err := json.Marshal(row.Hold)
	if err != nil {
		return nil
	}
	var in struct {
		Reason   string `json:"reason"`
		Scope    string `json:"scope"`
		Since    string `json:"since"`
		Limit    *int   `json:"limit"`
		InFlight *int64 `json:"in_flight"`
	}
	if json.Unmarshal(raw, &in) != nil || in.Reason == "" {
		return nil
	}
	return &IssueWIPHold{
		Reason: in.Reason, Scope: in.Scope, Since: normalizeWIPTime(in.Since), Limit: in.Limit, InFlight: in.InFlight,
		TaskID: uuidToString(row.TaskID), OwnerID: uuidToPtr(row.AgentID),
	}
}

func wipParkedFromRow(row db.ListWIPParkedByIssueRow) *IssueWIPParked {
	var in struct {
		From      string   `json:"from"`
		IdleSince *string  `json:"idle_since"`
		TTLHours  *float64 `json:"ttl_hours"`
		OwnerID   *string  `json:"wip_owner_id"`
	}
	if json.Unmarshal(row.Details, &in) != nil {
		return nil
	}
	parked := &IssueWIPParked{
		ParkedAt: timestampToString(row.CreatedAt), From: in.From, TTLHours: in.TTLHours, OwnerID: in.OwnerID,
		ActivityID: uuidToString(row.ActivityID),
	}
	if in.IdleSince != nil {
		since := normalizeWIPTime(*in.IdleSince)
		parked.IdleSince = &since
	}
	return parked
}

// normalizeWIPTime renders a timestamp stored inside jsonb the way the rest of
// the API renders one; text that is not a timestamp passes through.
func normalizeWIPTime(raw string) string {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999-07:00"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return raw
}

// fillAgentsWIP sets `wip` on every agent response: one count query for the
// workspace, whatever the number of agents.
func (h *Handler) fillAgentsWIP(ctx context.Context, workspaceID pgtype.UUID, settings []byte, agents ...*AgentResponse) {
	if len(agents) == 0 {
		return
	}
	cap := service.WIPCapFromSettings(settings)
	rows, err := h.Queries.CountWIPInFlightByOwner(ctx, db.CountWIPInFlightByOwnerParams{
		WorkspaceID: workspaceID, ExcludeCoordinators: cap.ExcludeCoordinators,
	})
	if err != nil {
		slog.Warn("wip read model: count owner slots failed", "error", err)
		return
	}
	counts := make(map[string]int64, len(rows))
	for _, row := range rows {
		counts[uuidToString(row.OwnerID)] = row.InFlight
	}
	for _, agent := range agents {
		agent.WIP = &AgentWIPResponse{Count: counts[agent.ID], Limit: cap.Limit, Enabled: cap.Limit > 0}
	}
}

// parseWIPOwnerFilter reads ?wip_owner=<agent id>. The zero value is no filter.
func parseWIPOwnerFilter(w http.ResponseWriter, r *http.Request) (pgtype.UUID, bool) {
	raw := r.URL.Query().Get("wip_owner")
	if raw == "" {
		return pgtype.UUID{}, true
	}
	return parseUUIDOrBadRequest(w, raw, "wip_owner")
}

// wipResumeBeforeWrite runs between the parked check and the status write. Tests
// use it to land a competing move in that window.
var wipResumeBeforeWrite = func() {}

// ResumeWIPParkedIssue restarts an issue the stale-WIP sweep parked. A restart
// is a new start, so it goes through UpdateIssue: the cap gate, the stamp, the
// workflow guards and the run all behave as for any other start, and an agent
// at its cap is refused with 409 wip_full. The issue goes back to the status it
// was parked from, or in_progress when that is not a started status any more.
func (h *Handler) ResumeWIPParkedIssue(w http.ResponseWriter, r *http.Request) {
	issue, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	rows, err := h.Queries.ListWIPParkedByIssue(r.Context(), db.ListWIPParkedByIssueParams{
		IssueIds: []pgtype.UUID{issue.ID}, WorkspaceID: issue.WorkspaceID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the parked mark")
		return
	}
	var mark *IssueWIPParked
	if len(rows) > 0 {
		mark = wipParkedFromRow(rows[0])
	}
	if mark == nil {
		writeErrorCode(w, http.StatusConflict, wipNotParkedCode, "this issue is not parked by WIP decay")
		return
	}
	target := wipResumeFallbackStatus
	if mark.From != "" && issuestatus.Category(r.Context(), h.Queries, issue.WorkspaceID, mark.From) == issuestatus.CategoryStarted {
		target = mark.From
	}
	// expected_revision pins the write to the issue this handler read: a move
	// that lands between the parked check and the write wins and answers 409.
	body, err := json.Marshal(map[string]any{"status": target, "expected_revision": issue.Revision})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode resume")
		return
	}
	wipResumeBeforeWrite()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	// The update answers into a buffer so the response can carry the issue's new
	// `wip`. The update response itself stays as it is: a handoff operation
	// replays it from the receipt, and the replay must match the first answer.
	captured := &capturedResponse{header: http.Header{}, status: http.StatusOK}
	h.UpdateIssue(captured, r)
	if captured.status == http.StatusOK {
		var resp IssueResponse
		if json.Unmarshal(captured.body.Bytes(), &resp) == nil {
			h.fillIssueWIP(r.Context(), issue.WorkspaceID, &resp)
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}
	for k, v := range captured.header {
		w.Header()[k] = v
	}
	w.WriteHeader(captured.status)
	_, _ = w.Write(captured.body.Bytes())
}

// capturedResponse buffers one handler response.
type capturedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *capturedResponse) Header() http.Header         { return c.header }
func (c *capturedResponse) WriteHeader(status int)      { c.status = status }
func (c *capturedResponse) Write(b []byte) (int, error) { return c.body.Write(b) }

// Settings written through the wip_cap and wip_decay patch fields. The cap's
// keys are read by service.WIPCapFromSettings and wip_finish_first_rank, the
// decay's by the sweep of CHE-12944. A field outside these lists is refused: a
// patch must not reach a key the reader would take unchecked.
const (
	wipCapMaxLimit       = 50
	wipCapMaxWaitMinutes = 99999
	wipDecayMaxStatuses  = 32
)

var (
	errWIPCapShape   = errors.New("wip_cap must be an object")
	errWIPDecayShape = errors.New("wip_decay must be an object")
)

func decodeWIPPatch(raw json.RawMessage, shape error) (map[string]any, error) {
	var patch map[string]any
	if err := json.Unmarshal(raw, &patch); err != nil || patch == nil {
		return nil, shape
	}
	return patch, nil
}

// canonicalWIPPatch rewrites a validated patch through the decoder so a number
// written `3.0` is stored `3`: the readers of these keys decode integers, and
// service.WIPCapFromSettings treats an unreadable limit as off.
func canonicalWIPPatch(raw json.RawMessage) json.RawMessage {
	var patch map[string]any
	if json.Unmarshal(raw, &patch) != nil {
		return raw
	}
	out, err := json.Marshal(patch)
	if err != nil {
		return raw
	}
	return out
}

func wipWholeNumber(v any, lo, hi float64) bool {
	n, ok := v.(float64)
	return ok && !math.IsNaN(n) && !math.IsInf(n, 0) && n == math.Trunc(n) && n >= lo && n <= hi
}

func validateWIPCapPatch(raw json.RawMessage) error {
	patch, err := decodeWIPPatch(raw, errWIPCapShape)
	if err != nil {
		return err
	}
	for key, v := range patch {
		switch key {
		case "limit":
			if !wipWholeNumber(v, 0, wipCapMaxLimit) {
				return fmt.Errorf("wip_cap.limit must be a whole number from 0 to %d; 0 turns the cap off", wipCapMaxLimit)
			}
		case "max_wait_minutes":
			if !wipWholeNumber(v, 1, wipCapMaxWaitMinutes) {
				return fmt.Errorf("wip_cap.max_wait_minutes must be a whole number from 1 to %d", wipCapMaxWaitMinutes)
			}
		case "exclude_coordinators", "urgent_bypass", "finish_first":
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("wip_cap.%s must be true or false", key)
			}
		default:
			return fmt.Errorf("wip_cap.%s is not settable; use limit, exclude_coordinators, urgent_bypass, finish_first or max_wait_minutes", key)
		}
	}
	return nil
}

func validateWIPDecayPatch(raw json.RawMessage) error {
	patch, err := decodeWIPPatch(raw, errWIPDecayShape)
	if err != nil {
		return err
	}
	for key, v := range patch {
		switch key {
		case "mode":
			if mode, _ := v.(string); !slices.Contains([]string{"off", "shadow", "act"}, mode) {
				return errors.New("wip_decay.mode must be off, shadow or act")
			}
		case "in_progress_hours", "blocked_hours":
			n, ok := v.(float64)
			if !ok || math.IsNaN(n) || n <= 0 || n > wipDecayMaxHours {
				return fmt.Errorf("wip_decay.%s must be a number of hours above 0 and at most %d", key, wipDecayMaxHours)
			}
		case "long_statuses":
			list, ok := v.([]any)
			if !ok || len(list) > wipDecayMaxStatuses {
				return fmt.Errorf("wip_decay.long_statuses must be a list of at most %d status keys", wipDecayMaxStatuses)
			}
			for _, item := range list {
				if s, ok := item.(string); !ok || s == "" {
					return errors.New("wip_decay.long_statuses must hold non-empty status keys")
				}
			}
		default:
			return fmt.Errorf("wip_decay.%s is not settable; use mode, in_progress_hours, blocked_hours or long_statuses", key)
		}
	}
	return nil
}
