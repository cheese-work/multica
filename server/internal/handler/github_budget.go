package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/multica-ai/multica/server/internal/ghbudget"
)

// The shared GitHub API budget, over HTTP (CHE-12696, slice A of CHE-12679).
// The broker runs on the daemon and cannot reach the ledger tables, so a run
// reserves, rechecks, completes or releases its cost through these four
// endpoints. Every reservation is scoped to a task: the installation must be
// one of the task's workspace, and a reservation of another installation is
// reported as not found.

const (
	budgetDeferredCode   = "github_budget_deferred"
	budgetExpiredCode    = "github_budget_reservation_expired"
	budgetNotFoundCode   = "github_budget_reservation_not_found"
	budgetDisabledCode   = "github_budget_unavailable"
	maxBudgetCost        = 100
	budgetBodyLimitBytes = 4096
)

// budgetHeaderKeys are the only response headers the ledger reads. Anything
// else in a Complete body is ignored.
var budgetHeaderKeys = []string{"X-RateLimit-Remaining", "X-RateLimit-Reset"}

// budgetLedger is the ledger of this handler, or nil when GitHub App access is
// not configured.
func (h *Handler) budgetLedger(w http.ResponseWriter) *ghbudget.Ledger {
	if h.ghBudget == nil {
		writeFeatureDisabled(w, budgetDisabledCode, "the GitHub API budget is not available on this server")
		return nil
	}
	return h.ghBudget
}

// writeBudgetError maps a ledger error to its response. It reports whether it
// wrote one.
func writeBudgetError(w http.ResponseWriter, err error) bool {
	var d *ghbudget.DeferredError
	switch {
	case err == nil:
		return false
	case errors.As(err, &d):
		w.Header().Set("Retry-After", retryAfterSeconds(d.DueAt))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": d.Error(), "code": budgetDeferredCode, "reason": string(d.Reason), "due_at": d.DueAt.UTC(),
		})
	case errors.Is(err, ghbudget.ErrReservationExpired):
		writeErrorCode(w, http.StatusGone, budgetExpiredCode, "the reservation expired; reserve again")
	case errors.Is(err, ghbudget.ErrReservationNotFound):
		writeErrorCode(w, http.StatusNotFound, budgetNotFoundCode, "no live reservation has that id")
	default:
		slog.Warn("github budget ledger failed", "error", err)
		writeError(w, http.StatusInternalServerError, "github budget ledger failed")
	}
	return true
}

func retryAfterSeconds(due time.Time) string {
	secs := int(time.Until(due).Seconds()) + 1
	if secs < 1 {
		secs = 1
	}
	return strconv.Itoa(secs)
}

// ReserveTaskGitHubBudget reserves cost requests on an installation of the
// task's workspace. 429 with due_at means not now; the caller moves its action
// there and never cancels it.
func (h *Handler) ReserveTaskGitHubBudget(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	ledger := h.budgetLedger(w)
	if ledger == nil {
		return
	}
	var req struct {
		InstallationID int64 `json:"installation_id"`
		// AccountLogin names the installation by its GitHub account when the
		// caller does not know the id (the daemon only knows the repo owner).
		AccountLogin string `json:"account_login"`
		Cost         int    `json:"cost"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, budgetBodyLimitBytes)).Decode(&req); err != nil ||
		(req.InstallationID <= 0 && strings.TrimSpace(req.AccountLogin) == "") || req.Cost <= 0 || req.Cost > maxBudgetCost {
		writeError(w, http.StatusBadRequest, "installation_id or account_login, and a cost of 1 to 100, are required")
		return
	}
	installs, err := h.Queries.ListGitHubInstallationsByWorkspace(r.Context(), parseUUID(workspaceID))
	if err != nil {
		slog.Warn("github budget: list installations failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load the workspace installations")
		return
	}
	var installationID int64
	for _, in := range installs {
		if !h.githubInstallationAllowed(in) {
			continue
		}
		if req.InstallationID > 0 && in.InstallationID == req.InstallationID ||
			req.InstallationID <= 0 && strings.EqualFold(in.AccountLogin, strings.TrimSpace(req.AccountLogin)) {
			installationID = in.InstallationID
			break
		}
	}
	if installationID == 0 {
		writeError(w, http.StatusForbidden, "the installation is not an installation of this workspace")
		return
	}
	res, err := ledger.Reserve(r.Context(), installationID, req.Cost)
	if writeBudgetError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reservation_id": res.ID(), "installation_id": res.Installation(), "cost": res.Cost(),
	})
}

// resumeTaskReservation loads the reservation of the URL and proves it belongs
// to an installation of the task's workspace. A reservation of another
// workspace answers exactly like an unknown id.
func (h *Handler) resumeTaskReservation(w http.ResponseWriter, r *http.Request) (*ghbudget.Reservation, bool) {
	_, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return nil, false
	}
	ledger := h.budgetLedger(w)
	if ledger == nil {
		return nil, false
	}
	res, err := ledger.Resume(r.Context(), chi.URLParam(r, "reservationId"))
	if writeBudgetError(w, err) {
		return nil, false
	}
	installs, err := h.Queries.ListGitHubInstallationsByWorkspace(r.Context(), parseUUID(workspaceID))
	if err != nil {
		slog.Warn("github budget: list installations failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load the workspace installations")
		return nil, false
	}
	for _, in := range installs {
		if in.InstallationID == res.Installation() {
			return res, true
		}
	}
	writeBudgetError(w, ghbudget.ErrReservationNotFound)
	return nil, false
}

// RecheckTaskGitHubBudget is the check at execution time: still reserved, not
// in backoff, floor intact with every other reservation counted.
func (h *Handler) RecheckTaskGitHubBudget(w http.ResponseWriter, r *http.Request) {
	res, ok := h.resumeTaskReservation(w, r)
	if !ok {
		return
	}
	if writeBudgetError(w, res.Recheck(r.Context())) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// CompleteTaskGitHubBudget settles a reservation after its call returned. The
// body carries the last response headers, or nothing when no usable response
// arrived. A second Complete finds no live reservation and answers 404.
func (h *Handler) CompleteTaskGitHubBudget(w http.ResponseWriter, r *http.Request) {
	res, ok := h.resumeTaskReservation(w, r)
	if !ok {
		return
	}
	var req struct {
		Headers map[string]string `json:"headers"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, budgetBodyLimitBytes)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid body: headers must be an object of strings")
			return
		}
	}
	var hdr http.Header
	for _, k := range budgetHeaderKeys {
		for name, v := range req.Headers {
			if http.CanonicalHeaderKey(name) == http.CanonicalHeaderKey(k) {
				if hdr == nil {
					hdr = http.Header{}
				}
				hdr.Set(k, v)
			}
		}
	}
	if writeBudgetError(w, res.Complete(r.Context(), hdr)) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ReleaseTaskGitHubBudget deletes the reservation of a call that was never
// sent. A second Release finds no live reservation and answers 404.
func (h *Handler) ReleaseTaskGitHubBudget(w http.ResponseWriter, r *http.Request) {
	res, ok := h.resumeTaskReservation(w, r)
	if !ok {
		return
	}
	if writeBudgetError(w, res.Release(r.Context())) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
