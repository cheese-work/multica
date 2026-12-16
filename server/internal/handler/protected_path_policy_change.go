package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A protected-path policy change that waits for a person (CHE-13172).
//
// The command line cannot sign a WebAuthn assertion, so it opens a pending
// change instead: the exact change (policy name, patterns or delete, and the
// digest it edits) is stored, and the CLI polls it. The owner opens the link in
// Settings > Guards, signs the change in the browser and the server applies it
// through the same signed write as a direct browser edit (CHE-13171). Nothing
// but that signed write ever touches the policy: a cancel, a rejection, an
// expiry or a stale base ends the change and leaves the policy as it was.
//
// A decision action was not used: a proposal needs an agent task token and an
// issue, and its outcome is readable only by a browser session, while this
// change is opened and polled by the owner's own CLI.

const (
	policyChangePending   = "pending"
	policyChangeApplied   = "applied"
	policyChangeCancelled = "cancelled"
	policyChangeRejected  = "rejected"
	policyChangeExpired   = "expired"
	policyChangeStale     = "stale"

	// policyChangeTTL is the longest a pending change waits for a signature; the
	// CLI asks for its own, shorter --timeout so a change never outlives the wait.
	policyChangeTTL = 15 * time.Minute
)

// policyChangeClosed is the 409: the change already ended, or ended while it was read.
type policyChangeClosed struct{ status string }

func (policyChangeClosed) Error() string {
	return "the protected-path policy change is no longer pending"
}

func writePolicyChangeClosed(writer http.ResponseWriter, status string) {
	writeJSON(writer, http.StatusConflict, map[string]any{
		"error": policyChangeClosed{}.Error(), "code": "change_" + status, "status": status,
	})
}

type protectedPathPolicyChangeView struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	Delete     bool     `json:"delete"`
	Patterns   []string `json:"patterns"`
	BaseSHA256 string   `json:"base_sha256"`
	AfterSHA   string   `json:"after_sha256"`
	ExpiresAt  string   `json:"expires_at"`
	SignPath   string   `json:"sign_path"`
}

func policyChangeToView(row db.ProtectedPathPolicyChange) protectedPathPolicyChangeView {
	return protectedPathPolicyChangeView{
		ID: uuidToString(row.ID), Name: row.Name, Status: row.Status, Delete: row.DeletePolicy, Patterns: row.Patterns,
		BaseSHA256: row.BaseSha256, AfterSHA: row.AfterSha256, ExpiresAt: row.ExpiresAt.Time.UTC().Format(time.RFC3339),
		// Relative to the workspace; the CLI and the web app add their own prefix.
		SignPath: "settings?tab=guard&protected_path_change=" + uuidToString(row.ID),
	}
}

func policyChangeOf(row db.ProtectedPathPolicyChange, assertion json.RawMessage) protectedPathPolicyChange {
	return protectedPathPolicyChange{
		Name: row.Name, Patterns: row.Patterns, Delete: row.DeletePolicy, Base: row.BaseSha256, After: row.AfterSha256, Assertion: assertion,
	}
}

// policyChangeCaller admits a person who owns the workspace. An agent or other
// machine credential never passes. interactive additionally demands a browser
// session, the only credential that carries a passkey; the CLI's token passes
// without it, for opening, reading and cancelling.
func (h *Handler) policyChangeCaller(writer http.ResponseWriter, request *http.Request, interactive, needPasskeys bool) (pgtype.UUID, db.Member, bool) {
	id := workspaceIDFromURL(request, "id")
	actorType, _ := h.resolveActor(request, requestUserID(request), id)
	if isGovernedFieldMachineActor(request, actorType) {
		writeError(writer, http.StatusForbidden, "only a person can change a protected-path policy")
		return pgtype.UUID{}, db.Member{}, false
	}
	var userID pgtype.UUID
	if interactive {
		var ok bool
		if userID, ok = interactiveCaller(writer, request); !ok {
			return userID, db.Member{}, false
		}
	} else {
		var err error
		if userID, err = util.ParseUUID(requestUserID(request)); err != nil {
			writeError(writer, http.StatusForbidden, errNotTheHuman.message)
			return userID, db.Member{}, false
		}
	}
	if needPasskeys && h.Passkeys == nil {
		writeFeatureDisabled(writer, "passkeys_unavailable", "passkeys are not configured")
		return userID, db.Member{}, false
	}
	member, ok := h.requireWorkspaceRole(writer, request, id, "workspace not found", "owner")
	return userID, member, ok
}

// settlePolicyChange reads one change of the workspace and ends it as expired
// when its time is up, so a reader never sees a pending change that can no
// longer be signed.
func (h *Handler) settlePolicyChange(writer http.ResponseWriter, request *http.Request, workspaceID pgtype.UUID) (db.ProtectedPathPolicyChange, bool) {
	changeID, ok := parseUUIDOrBadRequest(writer, chi.URLParam(request, "changeId"), "change id")
	if !ok {
		return db.ProtectedPathPolicyChange{}, false
	}
	row, err := h.Queries.GetProtectedPathPolicyChange(request.Context(), db.GetProtectedPathPolicyChangeParams{WorkspaceID: workspaceID, ID: changeID})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(writer, http.StatusNotFound, "protected-path policy change not found")
		return row, false
	}
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to read the policy change")
		return row, false
	}
	if row.Status == policyChangePending && !row.ExpiresAt.Time.After(time.Now()) {
		row = h.endPolicyChange(request.Context(), row, policyChangeExpired, pgtype.UUID{})
	}
	return row, true
}

// endPolicyChange moves a pending change to a terminal status and returns the
// row as it stands: the ended one, or the current one when another caller ended it first.
func (h *Handler) endPolicyChange(ctx context.Context, row db.ProtectedPathPolicyChange, status string, by pgtype.UUID) db.ProtectedPathPolicyChange {
	ended, err := h.Queries.ResolveProtectedPathPolicyChange(ctx, db.ResolveProtectedPathPolicyChangeParams{
		WorkspaceID: row.WorkspaceID, ID: row.ID, Status: status, ResolvedByUserID: by,
	})
	if err != nil {
		if current, readErr := h.Queries.GetProtectedPathPolicyChange(ctx, db.GetProtectedPathPolicyChangeParams{WorkspaceID: row.WorkspaceID, ID: row.ID}); readErr == nil {
			return current
		}
		return row
	}
	return ended
}

// policyChangeLifetime is the wait the caller asked for, capped at policyChangeTTL.
func policyChangeLifetime(asked time.Duration) time.Duration {
	if asked <= 0 || asked > policyChangeTTL {
		return policyChangeTTL
	}
	return asked
}

// OpenProtectedPathPolicyChange stores the exact change the CLI asks for and
// waits for the owner to sign it. It writes no policy.
func (h *Handler) OpenProtectedPathPolicyChange(writer http.ResponseWriter, request *http.Request) {
	userID, member, ok := h.policyChangeCaller(writer, request, false, true)
	if !ok {
		return
	}
	change, ok := readProtectedPathPolicyChange(writer, request, member.WorkspaceID, "open")
	if !ok {
		return
	}
	if len(change.Assertion) > 0 {
		writeError(writer, http.StatusBadRequest, "a pending change carries no assertion")
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), decisionActionDeadline)
	defer cancel()
	if _, _, err := checkProtectedPathPolicy(ctx, h.Queries, member.WorkspaceID, change); err != nil {
		if !writeProtectedPathPolicyCheckError(writer, err) {
			writeError(writer, http.StatusInternalServerError, "failed to read the policy")
		}
		return
	}
	row, err := h.Queries.CreateProtectedPathPolicyChange(ctx, db.CreateProtectedPathPolicyChangeParams{
		WorkspaceID: member.WorkspaceID, Name: change.Name, DeletePolicy: change.Delete, Patterns: change.Patterns,
		BaseSha256: change.Base, AfterSha256: change.After, RequestedByUserID: userID, TtlSeconds: policyChangeLifetime(change.TTL).Seconds(),
	})
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to open the policy change")
		return
	}
	writeJSON(writer, http.StatusCreated, policyChangeToView(row))
}

// GetProtectedPathPolicyChange reports where a change stands. The CLI polls it.
func (h *Handler) GetProtectedPathPolicyChange(writer http.ResponseWriter, request *http.Request) {
	_, member, ok := h.policyChangeCaller(writer, request, false, false)
	if !ok {
		return
	}
	row, ok := h.settlePolicyChange(writer, request, member.WorkspaceID)
	if !ok {
		return
	}
	writeJSON(writer, http.StatusOK, policyChangeToView(row))
}

// ListPendingProtectedPathPolicyChanges lists the changes waiting for the owner.
func (h *Handler) ListPendingProtectedPathPolicyChanges(writer http.ResponseWriter, request *http.Request) {
	_, member, ok := h.policyChangeCaller(writer, request, false, false)
	if !ok {
		return
	}
	rows, err := h.Queries.ListPendingProtectedPathPolicyChanges(request.Context(), member.WorkspaceID)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to list the policy changes")
		return
	}
	views := make([]protectedPathPolicyChangeView, 0, len(rows))
	for _, row := range rows {
		views = append(views, policyChangeToView(row))
	}
	writeJSON(writer, http.StatusOK, map[string]any{"changes": views})
}

// CancelProtectedPathPolicyChange ends a pending change without applying it.
// The CLI calls it when its wait times out or is interrupted.
func (h *Handler) CancelProtectedPathPolicyChange(writer http.ResponseWriter, request *http.Request) {
	userID, member, ok := h.policyChangeCaller(writer, request, false, false)
	if !ok {
		return
	}
	h.closePolicyChange(writer, request, member.WorkspaceID, userID, policyChangeCancelled)
}

// RejectProtectedPathPolicyChange is the owner's "no" in the browser. A reject
// is a browser action, so the CLI's token cancels instead.
func (h *Handler) RejectProtectedPathPolicyChange(writer http.ResponseWriter, request *http.Request) {
	userID, member, ok := h.policyChangeCaller(writer, request, true, false)
	if !ok {
		return
	}
	h.closePolicyChange(writer, request, member.WorkspaceID, userID, policyChangeRejected)
}

func (h *Handler) closePolicyChange(writer http.ResponseWriter, request *http.Request, workspaceID, userID pgtype.UUID, status string) {
	row, ok := h.settlePolicyChange(writer, request, workspaceID)
	if !ok {
		return
	}
	if row.Status == policyChangePending {
		row = h.endPolicyChange(request.Context(), row, status, userID)
	}
	if row.Status != status {
		writePolicyChangeClosed(writer, row.Status)
		return
	}
	writeJSON(writer, http.StatusOK, policyChangeToView(row))
}

// openChangeForSigning loads a change that can still be signed; one that ended
// is answered with how it ended.
func (h *Handler) openChangeForSigning(writer http.ResponseWriter, request *http.Request, workspaceID pgtype.UUID) (db.ProtectedPathPolicyChange, bool) {
	row, ok := h.settlePolicyChange(writer, request, workspaceID)
	if !ok {
		return row, false
	}
	if row.Status != policyChangePending {
		writePolicyChangeClosed(writer, row.Status)
		return row, false
	}
	return row, true
}

// writePolicyChangeCheckError answers the refusals a signing step can meet: a
// stale base ends the change; an ended change reports how it ended.
func (h *Handler) writePolicyChangeCheckError(ctx context.Context, writer http.ResponseWriter, row db.ProtectedPathPolicyChange, err error) bool {
	var stale protectedPathPolicyStale
	var closed policyChangeClosed
	switch {
	case errors.As(err, &stale):
		h.endPolicyChange(ctx, row, policyChangeStale, pgtype.UUID{})
		writeProtectedPathPolicyStale(writer, stale)
	case errors.As(err, &closed):
		if closed.status == policyChangeExpired {
			h.endPolicyChange(ctx, row, policyChangeExpired, pgtype.UUID{})
		}
		writePolicyChangeClosed(writer, closed.status)
	default:
		return writeProtectedPathPolicyCheckError(writer, err)
	}
	return true
}

// ChallengeProtectedPathPolicyChange opens the owner's assertion challenge for
// a pending change, over the exact change the CLI stored.
func (h *Handler) ChallengeProtectedPathPolicyChange(writer http.ResponseWriter, request *http.Request) {
	userID, member, ok := h.policyChangeCaller(writer, request, true, true)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), decisionActionDeadline)
	defer cancel()
	row, ok := h.openChangeForSigning(writer, request, member.WorkspaceID)
	if !ok {
		return
	}
	change := policyChangeOf(row, nil)
	if _, _, err := checkProtectedPathPolicy(ctx, h.Queries, member.WorkspaceID, change); err != nil {
		if !h.writePolicyChangeCheckError(ctx, writer, row, err) {
			writeError(writer, http.StatusInternalServerError, "failed to read the policy")
		}
		return
	}
	issued, err := h.Passkeys.IssueProtectedPathPolicyChange(ctx, userID, member.WorkspaceID, change.Name, change.Base, change.After)
	if err != nil {
		writeRevokeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, challengeResponse{
		ChallengeID: uuidToString(issued.ChallengeID), Options: issued.Options, ExpiresAt: issued.ExpiresAt,
	})
}

// ApproveProtectedPathPolicyChange applies a pending change once the owner's
// passkey assertion over it verifies. The signed write, the audit row and the
// change's own status move commit together or not at all.
func (h *Handler) ApproveProtectedPathPolicyChange(writer http.ResponseWriter, request *http.Request) {
	userID, member, ok := h.policyChangeCaller(writer, request, true, true)
	if !ok {
		return
	}
	var body struct {
		Assertion json.RawMessage `json:"assertion"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, enrollBodyLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeError(writer, http.StatusBadRequest, "invalid request body")
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), decisionActionDeadline)
	defer cancel()
	row, ok := h.openChangeForSigning(writer, request, member.WorkspaceID)
	if !ok {
		return
	}
	hooks := policyWriteHooks{
		// The change row is locked for the whole write, so a cancel cannot slip between the check and the write.
		Check: func(ctx context.Context, queries *db.Queries) error {
			locked, err := queries.GetProtectedPathPolicyChangeForUpdate(ctx, db.GetProtectedPathPolicyChangeForUpdateParams{WorkspaceID: row.WorkspaceID, ID: row.ID})
			if err != nil {
				return err
			}
			switch {
			case locked.Status != policyChangePending:
				return policyChangeClosed{locked.Status}
			case !locked.ExpiresAt.Time.After(time.Now()):
				return policyChangeClosed{policyChangeExpired}
			}
			return nil
		},
		Done: func(ctx context.Context, queries *db.Queries) error {
			_, err := queries.ResolveProtectedPathPolicyChange(ctx, db.ResolveProtectedPathPolicyChangeParams{
				WorkspaceID: row.WorkspaceID, ID: row.ID, Status: policyChangeApplied, ResolvedByUserID: userID,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return policyChangeClosed{policyChangeCancelled}
			}
			return err
		},
	}
	change := policyChangeOf(row, body.Assertion)
	if _, err := h.writeSignedProtectedPathPolicy(ctx, request, userID, member, change, hooks); err != nil {
		if h.writePolicyChangeCheckError(ctx, writer, row, err) || failedAudit(writer, request, err, protectedPathPolicyKind(change)) {
			return
		}
		writeRevokeError(writer, err)
		return
	}
	applied, err := h.Queries.GetProtectedPathPolicyChange(ctx, db.GetProtectedPathPolicyChangeParams{WorkspaceID: row.WorkspaceID, ID: row.ID})
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "the change was applied; failed to read it back")
		return
	}
	writeJSON(writer, http.StatusOK, policyChangeToView(applied))
}
