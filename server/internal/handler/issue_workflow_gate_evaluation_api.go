package handler

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Read side of the gate evaluation evidence (CHE-10255, CHE-9779 step 5):
//
//	GET /api/issue-workflows/{id}/gate-evaluations?since=&until=[&limit=]
//	GET /api/workflows/{id}/gate-evaluations                       (same handler)
//
// With compare_core and compare_plugin the answer is a per-attempt comparison of
// a core gate and the plugin gate that replaces it, not the raw rows. Every
// workspace member may read it; rows of an issue in a project the caller cannot
// see are left out.

const (
	gateEvaluationDefaultWindow = 24 * time.Hour
	gateEvaluationDefaultLimit  = 1000
	gateEvaluationMaxLimit      = 5000

	compareMatch    = "match"
	compareMismatch = "mismatch"
	compareGap      = "gap"
	compareError    = "error"
	// compareStale is an attempt the write refused with 409: neither gate gave a
	// verdict, so there is nothing to match.
	compareStale = "stale"
)

type GateEvaluationResponse struct {
	ID                 string  `json:"id"`
	AttemptID          string  `json:"attempt_id"`
	IssueID            string  `json:"issue_id"`
	FromStatus         string  `json:"from_status"`
	ToStatus           string  `json:"to_status"`
	SnapshotRevision   int64   `json:"snapshot_revision"`
	LockedRevision     int64   `json:"locked_revision"`
	Gate               string  `json:"gate"`
	Kind               string  `json:"kind"`
	Mode               string  `json:"mode"`
	Verdict            string  `json:"verdict"`
	Reason             string  `json:"reason"`
	PluginInvocationID *string `json:"plugin_invocation_id"`
	StatusActivityID   *string `json:"status_activity_id"`
	WriteOutcome       string  `json:"write_outcome"`
	CreatedAt          string  `json:"created_at"`
}

// GateEvaluationsResponse is the raw read. Truncated is true when more rows
// matched than limit allowed.
type GateEvaluationsResponse struct {
	WorkflowID  string                   `json:"workflow_id"`
	Since       string                   `json:"since"`
	Until       string                   `json:"until"`
	Truncated   bool                     `json:"truncated"`
	Evaluations []GateEvaluationResponse `json:"evaluations"`
}

// GateSideResponse is one gate's verdict in an attempt.
type GateSideResponse struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
}

// GateAttemptResponse is one attempt of the comparison. A gap has no attempt id
// and no sides: a committed move left no row.
type GateAttemptResponse struct {
	Result       string `json:"result"`
	AttemptID    string `json:"attempt_id,omitempty"`
	IssueID      string `json:"issue_id"`
	FromStatus   string `json:"from_status"`
	ToStatus     string `json:"to_status"`
	At           string `json:"at"`
	WriteOutcome string `json:"write_outcome,omitempty"`
	// StatusActivityID is the status_changed row of the move: set on a committed
	// attempt and on a gap, the key that ties a move to its rows.
	StatusActivityID string            `json:"status_activity_id,omitempty"`
	Core             *GateSideResponse `json:"core,omitempty"`
	Plugin           *GateSideResponse `json:"plugin,omitempty"`
	Note             string            `json:"note,omitempty"`
	at               time.Time
}

// GateCompareResponse is the comparison read.
type GateCompareResponse struct {
	WorkflowID string                `json:"workflow_id"`
	Since      string                `json:"since"`
	Until      string                `json:"until"`
	Truncated  bool                  `json:"truncated"`
	Core       string                `json:"core"`
	Plugin     string                `json:"plugin"`
	Summary    map[string]int        `json:"summary"`
	Attempts   []GateAttemptResponse `json:"attempts"`
}

func gateEvaluationToResponse(e db.WorkflowGateEvaluation) GateEvaluationResponse {
	resp := GateEvaluationResponse{
		ID: uuidToString(e.ID), AttemptID: uuidToString(e.AttemptID), IssueID: uuidToString(e.IssueID),
		FromStatus: e.FromStatus, ToStatus: e.ToStatus,
		SnapshotRevision: e.SnapshotRevision, LockedRevision: e.LockedRevision,
		Gate: e.Gate, Kind: e.Kind, Mode: e.Mode, Verdict: e.Verdict, Reason: e.Reason,
		WriteOutcome: e.WriteOutcome, CreatedAt: timestampToString(e.CreatedAt),
	}
	if e.PluginInvocationID.Valid {
		id := uuidToString(e.PluginInvocationID)
		resp.PluginInvocationID = &id
	}
	if e.StatusActivityID.Valid {
		id := uuidToString(e.StatusActivityID)
		resp.StatusActivityID = &id
	}
	return resp
}

// sameGate compares two gate strings the way a person writes them: whitespace
// inside plugin(key, hook) does not matter.
func sameGate(a, b string) bool {
	return strings.Join(strings.Fields(a), "") == strings.Join(strings.Fields(b), "")
}

// compareGateAttempts pairs the rows of core and plugin per attempt. rows come
// in time order; so do the attempts. An attempt that names neither gate is not
// part of this comparison.
func compareGateAttempts(rows []db.WorkflowGateEvaluation, core, plugin string) []GateAttemptResponse {
	type pair struct {
		core, plugin *db.WorkflowGateEvaluation
		first        db.WorkflowGateEvaluation
	}
	pairs := map[[16]byte]*pair{}
	var order [][16]byte
	for i := range rows {
		row := &rows[i]
		var p *pair
		var side **db.WorkflowGateEvaluation
		switch {
		case row.Kind == gateKindPlugin && sameGate(row.Gate, plugin):
		case row.Kind == gateKindCore && sameGate(row.Gate, core):
		default:
			continue
		}
		p = pairs[row.AttemptID.Bytes]
		if p == nil {
			p = &pair{first: *row}
			pairs[row.AttemptID.Bytes] = p
			order = append(order, row.AttemptID.Bytes)
		}
		if row.Kind == gateKindPlugin {
			side = &p.plugin
		} else {
			side = &p.core
		}
		if *side == nil {
			*side = row
		}
	}
	out := make([]GateAttemptResponse, 0, len(order))
	for _, key := range order {
		p := pairs[key]
		attempt := GateAttemptResponse{
			AttemptID: uuidToString(p.first.AttemptID), IssueID: uuidToString(p.first.IssueID),
			FromStatus: p.first.FromStatus, ToStatus: p.first.ToStatus,
			At: timestampToString(p.first.CreatedAt), WriteOutcome: p.first.WriteOutcome, at: p.first.CreatedAt.Time,
		}
		if p.first.StatusActivityID.Valid {
			attempt.StatusActivityID = uuidToString(p.first.StatusActivityID)
		}
		if p.core != nil {
			attempt.Core = &GateSideResponse{Verdict: p.core.Verdict, Reason: p.core.Reason}
		}
		if p.plugin != nil {
			attempt.Plugin = &GateSideResponse{Verdict: p.plugin.Verdict, Reason: p.plugin.Reason}
		}
		switch {
		case attempt.Core == nil || attempt.Plugin == nil:
			attempt.Result = compareError
			missing := core
			if attempt.Plugin == nil {
				missing = plugin
			}
			attempt.Note = "the attempt has no evaluation row for " + missing
		case attempt.Core.Verdict == gateVerdictStale || attempt.Plugin.Verdict == gateVerdictStale:
			attempt.Result = compareStale
		case attempt.Core.Verdict == gateVerdictError || attempt.Plugin.Verdict == gateVerdictError:
			attempt.Result = compareError
		case attempt.Core.Verdict == attempt.Plugin.Verdict:
			attempt.Result = compareMatch
		default:
			attempt.Result = compareMismatch
		}
		out = append(out, attempt)
	}
	return out
}

// gateEvaluationWindow reads since, until and limit. since defaults to a day
// before until, until to now.
func gateEvaluationWindow(r *http.Request) (since, until time.Time, limit int, problem string) {
	q := r.URL.Query()
	until = time.Now().UTC()
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return since, until, 0, "until must be an RFC 3339 time"
		}
		until = t.UTC()
	}
	since = until.Add(-gateEvaluationDefaultWindow)
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return since, until, 0, "since must be an RFC 3339 time"
		}
		since = t.UTC()
	}
	if !since.Before(until) {
		return since, until, 0, "since must be before until"
	}
	limit = gateEvaluationDefaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > gateEvaluationMaxLimit {
			return since, until, 0, "limit must be between 1 and " + strconv.Itoa(gateEvaluationMaxLimit)
		}
		limit = n
	}
	return since, until, limit, ""
}

func (h *Handler) ListWorkflowGateEvaluations(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	idUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workflow id")
	if !ok {
		return
	}
	workflow, err := h.Queries.GetIssueWorkflow(r.Context(), db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	since, until, limit, problem := gateEvaluationWindow(r)
	if problem != "" {
		writeError(w, http.StatusBadRequest, problem)
		return
	}
	core, plugin := r.URL.Query().Get("compare_core"), r.URL.Query().Get("compare_plugin")
	if (core == "") != (plugin == "") {
		writeError(w, http.StatusBadRequest, "compare_core and compare_plugin go together")
		return
	}
	if plugin != "" {
		if g, err := issueworkflow.ParseGuard(plugin); err != nil || g.Kind != issueworkflow.GuardPlugin {
			writeError(w, http.StatusBadRequest, "compare_plugin must be a plugin(<key>, <hook>) gate")
			return
		}
		if g, err := issueworkflow.ParseGuard(core); err != nil || g.Kind == issueworkflow.GuardPlugin {
			writeError(w, http.StatusBadRequest, "compare_core must be a core gate")
			return
		}
	}
	hidden, err := h.hiddenProjects(r, workspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read gate evaluations")
		return
	}
	// One row past the limit tells the caller the answer is cut.
	rows, err := h.Queries.ListWorkflowGateEvaluations(r.Context(), db.ListWorkflowGateEvaluationsParams{
		WorkspaceID: wsUUID, WorkflowID: idUUID,
		Since:            pgtype.Timestamptz{Time: since, Valid: true},
		Until:            pgtype.Timestamptz{Time: until, Valid: true},
		HiddenProjectIds: hidden.Param(), RowLimit: int32(limit + 1),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read gate evaluations")
		return
	}
	truncated := len(rows) > limit
	if truncated {
		rows = rows[:limit]
	}
	if plugin == "" {
		out := make([]GateEvaluationResponse, len(rows))
		for i, row := range rows {
			out[i] = gateEvaluationToResponse(row)
		}
		writeJSON(w, http.StatusOK, GateEvaluationsResponse{
			WorkflowID: uuidToString(idUUID), Since: since.Format(time.RFC3339), Until: until.Format(time.RFC3339),
			Truncated: truncated, Evaluations: out,
		})
		return
	}

	attempts := compareGateAttempts(rows, core, plugin)
	// A gap is a committed move into a step that names the plugin gate with no
	// row beside it: a write path that does not leave evidence.
	def, err := issueworkflow.Decode(workflow)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the workflow")
		return
	}
	var statuses []string
	for _, step := range def.Steps {
		for _, e := range step.Entry {
			if e.Mode != issueworkflow.EntryModeOff && sameGate(e.Guard, plugin) {
				statuses = append(statuses, step.StatusKey)
				break
			}
		}
	}
	if len(statuses) > 0 {
		moves, err := h.Queries.ListUngatedWorkflowMoves(r.Context(), db.ListUngatedWorkflowMovesParams{
			WorkspaceID: wsUUID, WorkflowID: idUUID, ToStatuses: statuses,
			Since:            pgtype.Timestamptz{Time: since, Valid: true},
			Until:            pgtype.Timestamptz{Time: until, Valid: true},
			HiddenProjectIds: hidden.Param(), RowLimit: int32(limit + 1),
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read gate evaluations")
			return
		}
		if len(moves) > limit {
			moves, truncated = moves[:limit], true
		}
		for _, m := range moves {
			attempts = append(attempts, GateAttemptResponse{
				Result: compareGap, StatusActivityID: uuidToString(m.ActivityID), IssueID: uuidToString(m.IssueID), FromStatus: m.FromStatus, ToStatus: m.ToStatus,
				At: timestampToString(m.CreatedAt), WriteOutcome: gateOutcomeCommitted, at: m.CreatedAt.Time,
				Note: "a committed move into " + m.ToStatus + " has no evaluation row",
			})
		}
		sort.SliceStable(attempts, func(i, j int) bool { return attempts[i].at.Before(attempts[j].at) })
	}
	summary := map[string]int{compareMatch: 0, compareMismatch: 0, compareGap: 0, compareError: 0, compareStale: 0}
	for _, a := range attempts {
		summary[a.Result]++
	}
	writeJSON(w, http.StatusOK, GateCompareResponse{
		WorkflowID: uuidToString(idUUID), Since: since.Format(time.RFC3339), Until: until.Format(time.RFC3339),
		Truncated: truncated, Core: core, Plugin: plugin, Summary: summary, Attempts: attempts,
	})
}
