package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
)

// Recovery claims hold the paced slots automatic retries wait on. An owner or
// admin can list the open claims and settle the stale ones that have no live
// work behind them, so a stuck workspace is cleared from the product instead of
// from the database.

const (
	recoveryClaimListDefault = 200
	recoveryClaimListMax     = 500
)

// RecoveryClaimResponse is one open claim.
type RecoveryClaimResponse struct {
	ID              string  `json:"id"`
	State           string  `json:"state"`
	Mode            string  `json:"mode"`
	IssueID         *string `json:"issue_id"`
	FailedTaskID    string  `json:"failed_task_id"`
	SuccessorTaskID *string `json:"successor_task_id"`
	ClaimedAt       string  `json:"claimed_at"`
	AgeSeconds      int64   `json:"age_seconds"`
	// Stale: past the reaper's window. Live: a task it dispatched can still
	// run; a live claim is never reconciled.
	Stale bool `json:"stale"`
	Live  bool `json:"live"`
	// Paced: the claim counts toward wait_cap. A native_resume claim is
	// listed but exempt, so reconciling it frees no slot.
	Paced bool `json:"paced"`
}

func optionalUUID(u pgtype.UUID) *string {
	if !u.Valid {
		return nil
	}
	s := util.UUIDToString(u)
	return &s
}

func (h *Handler) recoveryClaimStore(w http.ResponseWriter) *service.RecoveryClaimStore {
	if h.TaskService == nil || h.TaskService.RecoveryClaims == nil {
		writeError(w, http.StatusServiceUnavailable, "recovery claims are not available on this server")
		return nil
	}
	return h.TaskService.RecoveryClaims
}

// encodeRecoveryClaimCursor is the opaque page token for a keyset position.
func encodeRecoveryClaimCursor(c *service.RecoveryClaimCursor) string {
	raw := c.ClaimedAt.UTC().Format(time.RFC3339Nano) + "|" + util.UUIDToString(c.ID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeRecoveryClaimCursor(token string) (*service.RecoveryClaimCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, err
	}
	at, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return nil, errors.New("malformed cursor")
	}
	claimedAt, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, err
	}
	uid, err := util.ParseUUID(id)
	if err != nil {
		return nil, err
	}
	return &service.RecoveryClaimCursor{ClaimedAt: claimedAt, ID: uid}, nil
}

// ListRecoveryClaims answers GET /api/workspaces/{id}/recovery-claims: one page
// of the workspace's open claims, oldest first. Query: limit, cursor (the
// next_cursor of the previous page). next_cursor is null on the last page.
func (h *Handler) ListRecoveryClaims(w http.ResponseWriter, r *http.Request) {
	if isMachineCredentialActor(r) {
		writeError(w, http.StatusForbidden, "this endpoint is only available to human actors")
		return
	}
	workspaceID := chi.URLParam(r, "id")
	if _, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin"); !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	limit := recoveryClaimListDefault
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > recoveryClaimListMax {
			writeError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		limit = n
	}
	var cursor *service.RecoveryClaimCursor
	if v := r.URL.Query().Get("cursor"); v != "" {
		c, err := decodeRecoveryClaimCursor(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		cursor = c
	}
	store := h.recoveryClaimStore(w)
	if store == nil {
		return
	}
	now := time.Now()
	open, next, err := store.ListOpenPage(r.Context(), wsUUID, limit, cursor)
	if err != nil {
		slog.Error("list recovery claims failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list recovery claims")
		return
	}
	out := make([]RecoveryClaimResponse, len(open))
	for i, c := range open {
		out[i] = RecoveryClaimResponse{
			ID: util.UUIDToString(c.ID), State: c.State, Mode: c.Mode,
			IssueID: optionalUUID(c.IssueID), FailedTaskID: util.UUIDToString(c.FailedTaskID),
			SuccessorTaskID: optionalUUID(c.SuccessorTaskID),
			ClaimedAt:       c.ClaimedAt.UTC().Format(time.RFC3339),
			AgeSeconds:      int64(c.Age(now).Seconds()),
			Stale:           c.Stale(now), Live: c.Live, Paced: c.Paced(),
		}
	}
	var nextCursor *string
	if next != nil {
		token := encodeRecoveryClaimCursor(next)
		nextCursor = &token
	}
	writeJSON(w, http.StatusOK, map[string]any{"claims": out, "next_cursor": nextCursor})
}

// ReconcileRecoveryClaims answers POST /api/workspaces/{id}/recovery-claims/reconcile.
// Body: {"claim_id": "<uuid>"} narrows it to one claim; an empty body settles
// every stale claim with no live work, up to one bounded batch (200); the
// response's "more" is true when another batch may remain. The reaper runs first, so a claim with a
// finished task settles by that task's outcome; the rest settle as reconciled,
// with an audit row in the same transaction.
func (h *Handler) ReconcileRecoveryClaims(w http.ResponseWriter, r *http.Request) {
	if isMachineCredentialActor(r) {
		writeError(w, http.StatusForbidden, "this endpoint is only available to human actors")
		return
	}
	workspaceID := chi.URLParam(r, "id")
	if _, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin"); !ok {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	var req struct {
		ClaimID string `json:"claim_id"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	var claimID pgtype.UUID
	if req.ClaimID != "" {
		if claimID, ok = parseUUIDOrBadRequest(w, req.ClaimID, "claim_id"); !ok {
			return
		}
	}
	store := h.recoveryClaimStore(w)
	if store == nil {
		return
	}
	ctx := r.Context()
	now := time.Now()
	if err := store.ReapSettled(ctx, wsUUID, now); err != nil {
		slog.Error("reap recovery claims failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to reap recovery claims")
		return
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reconcile recovery claims")
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	n, err := store.ReconcileIn(ctx, tx, wsUUID, claimID, now)
	if err != nil {
		slog.Error("reconcile recovery claims failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to reconcile recovery claims")
		return
	}
	scope := "all"
	if req.ClaimID != "" {
		scope = req.ClaimID
	}
	if err := h.writeAudit(ctx, h.Queries.WithTx(tx), r, auditInput{
		Kind:        "workspace.recovery_claim.reconcile",
		WorkspaceID: wsUUID,
		TargetID:    wsUUID,
		Before:      map[string]any{"scope": scope},
		After:       map[string]any{"scope": scope, "claims_reconciled": n},
	}); err != nil {
		writeAuditFailure(w, r, err, "workspace.recovery_claim.reconcile")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reconcile recovery claims")
		return
	}
	// more: the batch bound was hit, so another stale claim may remain.
	writeJSON(w, http.StatusOK, map[string]any{"reconciled": n, "more": service.ReconcileMayHaveMore(n)})
}
