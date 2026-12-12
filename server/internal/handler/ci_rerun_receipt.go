package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CI rerun receipts (CHE-12697, slice 2 of CHE-12606). The daemon broker opens
// a receipt (`started`) before it asks GitHub to rerun a failed workflow run
// and closes it as `completed`, `refused` or `unknown`. The issue page reads
// the receipts back.

const (
	ciRerunPhaseStarted   = "started"
	ciRerunPhaseCompleted = "completed"
	ciRerunPhaseRefused   = "refused"
	ciRerunPhaseUnknown   = "unknown"

	// ciRerunMaxReason bounds a stored refusal reason, in bytes.
	ciRerunMaxReason = 2000
	ciRerunMaxField  = 512
)

// ciRerunOutcomes maps a closing phase to the outcome it must carry.
var ciRerunOutcomes = map[string]string{
	ciRerunPhaseCompleted: "rerun",
	ciRerunPhaseRefused:   "refused",
	ciRerunPhaseUnknown:   "unknown",
}

type ciRerunReceiptRequest struct {
	Phase   string `json:"phase"`
	Repo    string `json:"repo"`
	PR      int32  `json:"pr"`
	HeadSHA string `json:"head_sha"`
	RunID   int64  `json:"run_id"`
	Attempt int32  `json:"attempt"`
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// CIRerunReceiptResponse is one receipt as the issue page reads it.
type CIRerunReceiptResponse struct {
	ID        string  `json:"id"`
	IssueID   string  `json:"issue_id"`
	TaskID    *string `json:"task_id"`
	Repo      string  `json:"repo"`
	PR        int32   `json:"pr"`
	HeadSHA   string  `json:"head_sha"`
	RunID     int64   `json:"run_id"`
	Attempt   int32   `json:"attempt"`
	State     string  `json:"state"`
	Outcome   string  `json:"outcome"`
	Reason    string  `json:"reason"`
	StartedAt string  `json:"started_at"`
	ClosedAt  *string `json:"closed_at"`
}

func ciRerunReceiptToResponse(r db.CiRerunReceipt) CIRerunReceiptResponse {
	var taskID *string
	if r.TaskID.Valid {
		s := uuidToString(r.TaskID)
		taskID = &s
	}
	return CIRerunReceiptResponse{
		ID: uuidToString(r.ID), IssueID: uuidToString(r.IssueID), TaskID: taskID,
		Repo: r.Repo, PR: r.Pr, HeadSHA: r.HeadSha, RunID: r.RunID, Attempt: r.Attempt,
		State: r.State, Outcome: r.Outcome, Reason: r.Reason,
		StartedAt: timestampToString(r.StartedAt), ClosedAt: timestampToPtr(r.ClosedAt),
	}
}

// validate returns a message when the request is not a well-formed receipt.
func (q *ciRerunReceiptRequest) validate() string {
	q.Repo, q.HeadSHA, q.Reason = strings.TrimSpace(q.Repo), strings.TrimSpace(q.HeadSHA), strings.TrimSpace(q.Reason)
	switch {
	case q.Repo == "" || len(q.Repo) > ciRerunMaxField:
		return "repo is required"
	case q.HeadSHA == "" || len(q.HeadSHA) > ciRerunMaxField:
		return "head_sha is required"
	case q.PR <= 0:
		return "pr must be a PR number"
	case q.RunID <= 0:
		return "run_id must be a workflow run id"
	case q.Attempt <= 1:
		return "attempt must be the attempt the rerun starts (2 or more)"
	}
	if utf8.RuneCountInString(q.Reason) > ciRerunMaxReason {
		q.Reason = string([]rune(q.Reason)[:ciRerunMaxReason])
	}
	if q.Phase == ciRerunPhaseStarted {
		if q.Outcome != "" || q.Reason != "" {
			return "a started receipt has no outcome or reason"
		}
		return ""
	}
	want, ok := ciRerunOutcomes[q.Phase]
	if !ok {
		return "phase must be started, completed, refused or unknown"
	}
	if q.Outcome != want {
		return "outcome of a " + q.Phase + " receipt must be " + want
	}
	if q.Phase == ciRerunPhaseRefused && q.Reason == "" {
		return "a refused receipt needs a reason"
	}
	return ""
}

// WriteCIRerunReceipt stores one receipt phase for a running task.
//
//	POST /api/daemon/tasks/{id}/ci-rerun-receipts
//
// `started` claims the run attempt once; 409 means it was already claimed (by
// this task or another), so the caller must not rerun. A closing phase closes the open receipt of the same
// task once; repeating the same close is a no-op.
func (h *Handler) WriteCIRerunReceipt(w http.ResponseWriter, r *http.Request) {
	// A runtime daemon credential only: a user or a PAT never writes a receipt.
	if path := middleware.DaemonAuthPathFromContext(r.Context()); middleware.DaemonWorkspaceIDFromContext(r.Context()) == "" ||
		(path != "" && path != middleware.DaemonAuthPathDaemonToken) {
		writeErrorCode(w, http.StatusForbidden, "daemon_credential_required", "CI rerun receipts need the runtime daemon credential")
		return
	}
	task, wsID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	var req ciRerunReceiptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_body", "invalid request body")
		return
	}
	if msg := req.validate(); msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_receipt", msg)
		return
	}
	if !task.IssueID.Valid {
		writeErrorCode(w, http.StatusUnprocessableEntity, "task_has_no_issue", "a CI rerun receipt needs a task on an issue")
		return
	}
	ws := parseUUID(wsID)
	ctx := r.Context()

	if req.Phase == ciRerunPhaseStarted {
		if task.Status != "running" {
			writeErrorCode(w, http.StatusConflict, "task_not_running", "task is not running")
			return
		}
		row, err := h.Queries.OpenCIRerunReceipt(ctx, db.OpenCIRerunReceiptParams{
			WorkspaceID: ws, IssueID: task.IssueID, TaskID: task.ID, Repo: req.Repo,
			Pr: req.PR, HeadSha: req.HeadSHA, RunID: req.RunID, Attempt: req.Attempt,
		})
		if isNotFound(err) {
			writeErrorCode(w, http.StatusConflict, "receipt_already_claimed", "this run attempt already has a receipt; it is rerun once, so do not rerun it again")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to store the receipt")
			return
		}
		writeJSON(w, http.StatusOK, ciRerunReceiptToResponse(row))
		return
	}

	row, err := h.Queries.CloseCIRerunReceipt(ctx, db.CloseCIRerunReceiptParams{
		State: req.Phase, Outcome: req.Outcome, Reason: req.Reason,
		WorkspaceID: ws, Repo: req.Repo, RunID: req.RunID, Attempt: req.Attempt, TaskID: task.ID,
	})
	if isNotFound(err) {
		// No open receipt of this task: say whether it never opened or is closed.
		prev, gerr := h.Queries.GetCIRerunReceiptForTask(ctx, db.GetCIRerunReceiptForTaskParams{
			WorkspaceID: ws, Repo: req.Repo, RunID: req.RunID, Attempt: req.Attempt, TaskID: task.ID,
		})
		switch {
		case isNotFound(gerr):
			writeErrorCode(w, http.StatusConflict, "receipt_not_started", "no started receipt for this run attempt")
		case gerr != nil:
			writeError(w, http.StatusInternalServerError, "failed to store the receipt")
		case prev.State == req.Phase && prev.Reason == req.Reason:
			writeJSON(w, http.StatusOK, ciRerunReceiptToResponse(prev))
		default:
			writeErrorCode(w, http.StatusConflict, "receipt_closed", "the receipt is already closed as "+prev.State)
		}
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to store the receipt")
		return
	}
	writeJSON(w, http.StatusOK, ciRerunReceiptToResponse(row))
}

// ListCIRerunReceipts returns the CI rerun receipts of an issue, newest first.
//
//	GET /api/issues/{id}/ci-rerun-receipts
func (h *Handler) ListCIRerunReceipts(w http.ResponseWriter, r *http.Request) {
	issue, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	rows, err := h.Queries.ListCIRerunReceiptsByIssue(r.Context(), db.ListCIRerunReceiptsByIssueParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list CI rerun receipts")
		return
	}
	out := make([]CIRerunReceiptResponse, 0, len(rows))
	for _, row := range rows {
		out = append(out, ciRerunReceiptToResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"receipts": out})
}
