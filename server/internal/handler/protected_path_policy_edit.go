package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A person writes a protected-path policy with a passkey (CHE-13171). The
// write, a replace or a delete, is signed over the workspace, the policy name,
// the digest of the version it edits (base) and the digest of the version it
// leaves (after). A stale page cannot overwrite a newer policy: the base no
// longer matches and the server answers 409 with the current version. Only a
// browser session carries the passkey, so a token caller never writes.
//
// Who may write: the workspace owner only, as for the guard policy and the
// decision gate (CHE-13171 criterion 3: non-owners stay 403, admins included).
// The write is signed with the owner's own passkey.

const (
	protectedPathPolicyUpdateKind = "workspace.protected_path_policy.update"
	protectedPathPolicyDeleteKind = "workspace.protected_path_policy.delete"
)

// protectedPathPolicyDigest is the version of one named policy: its patterns, or
// nil patterns for a name with no stored row (the initial policy then serves).
func protectedPathPolicyDigest(workspaceID pgtype.UUID, name string, patterns []string) string {
	encoded, _ := json.Marshal(struct {
		Workspace string   `json:"workspace_id"`
		Name      string   `json:"name"`
		Patterns  []string `json:"patterns"`
	}{uuidToString(workspaceID), name, patterns})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// protectedPathPolicyStale is the 409: the policy changed since the page read it.
type protectedPathPolicyStale struct{ current protectedPathPolicyView }

func (protectedPathPolicyStale) Error() string {
	return "stale_base: the protected-path policy changed since you read it"
}

var errNoStoredPolicy = errors.New("no stored policy with that name")

func writeProtectedPathPolicyStale(writer http.ResponseWriter, stale protectedPathPolicyStale) {
	writeJSON(writer, http.StatusConflict, map[string]any{
		"error": stale.Error(), "code": "stale_base", "current_sha256": stale.current.SHA256,
		"patterns": stale.current.Patterns, "source": stale.current.Source,
	})
}

// protectedPathPolicyCurrent is the version a write is based on, read through queries.
func protectedPathPolicyCurrent(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, name string) (protectedPathPolicyView, *db.ProtectedPathPolicy, error) {
	row, err := queries.GetProtectedPathPolicy(ctx, db.GetProtectedPathPolicyParams{WorkspaceID: workspaceID, Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return initialPolicyView(workspaceID, name), nil, nil
	}
	if err != nil {
		return protectedPathPolicyView{}, nil, err
	}
	return storedPolicyView(row), &row, nil
}

// policyWriteCaller admits only a person with an interactive session who is an
// owner of the workspace, on a server that has passkeys configured.
func (h *Handler) policyWriteCaller(writer http.ResponseWriter, request *http.Request) (pgtype.UUID, db.Member, bool) {
	id := workspaceIDFromURL(request, "id")
	actorType, _ := h.resolveActor(request, requestUserID(request), id)
	if isGovernedFieldMachineActor(request, actorType) {
		writeError(writer, http.StatusForbidden, "only a person can write a protected-path policy")
		return pgtype.UUID{}, db.Member{}, false
	}
	userID, ok := interactiveCaller(writer, request)
	if !ok {
		return userID, db.Member{}, false
	}
	if h.Passkeys == nil {
		writeFeatureDisabled(writer, "passkeys_unavailable", "passkeys are not configured")
		return userID, db.Member{}, false
	}
	member, ok := h.requireWorkspaceRole(writer, request, id, "workspace not found", "owner")
	return userID, member, ok
}

type protectedPathPolicyBody struct {
	Patterns   []string        `json:"patterns"`
	Delete     bool            `json:"delete"`
	BaseSHA256 string          `json:"base_sha256"`
	Assertion  json.RawMessage `json:"assertion"`
	// TTLSeconds is how long a pending change may wait (mode "open" only).
	TTLSeconds int `json:"ttl_seconds"`
}

// protectedPathPolicyChange is one validated write: a replace with patterns, or
// a delete. After is the digest of the version the write leaves.
type protectedPathPolicyChange struct {
	Name      string
	Patterns  []string
	Delete    bool
	Base      string
	After     string
	Assertion json.RawMessage
	// TTL is how long a pending change waits for a signature; 0 for a direct write.
	TTL time.Duration
}

// readProtectedPathPolicyChange decodes and validates the body. mode is "put",
// "delete", "challenge" or "open"; only a challenge or an open says in its body which of the two it is.
func readProtectedPathPolicyChange(writer http.ResponseWriter, request *http.Request, workspaceID pgtype.UUID, mode string) (protectedPathPolicyChange, bool) {
	var change protectedPathPolicyChange
	name := chi.URLParam(request, "name")
	if !policyName.MatchString(name) {
		writeError(writer, http.StatusBadRequest, "invalid policy name")
		return change, false
	}
	var body protectedPathPolicyBody
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, enrollBodyLimit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeError(writer, http.StatusBadRequest, "invalid request body")
		return change, false
	}
	asks := mode == "challenge" || mode == "open"
	del := mode == "delete" || (asks && body.Delete)
	switch {
	case mode != "open" && body.TTLSeconds != 0:
		writeError(writer, http.StatusBadRequest, "ttl_seconds applies only to a pending change")
		return change, false
	case body.TTLSeconds < 0:
		writeError(writer, http.StatusBadRequest, "ttl_seconds must be positive")
		return change, false
	case del && body.Patterns != nil, !asks && body.Delete:
		writeError(writer, http.StatusBadRequest, "a delete carries no patterns")
		return change, false
	case !del && (len(body.Patterns) == 0 || len(body.Patterns) > maxPolicyPatterns || slices.ContainsFunc(body.Patterns, func(p string) bool { return !validPolicyPattern(p) })):
		writeError(writer, http.StatusBadRequest, "patterns must hold 1 to 64 relative paths without '..'")
		return change, false
	}
	if len(body.BaseSHA256) != 64 {
		writeError(writer, http.StatusBadRequest, "base_sha256 must be the digest the page read")
		return change, false
	}
	change = protectedPathPolicyChange{Name: name, Patterns: body.Patterns, Delete: del, Base: body.BaseSHA256, Assertion: body.Assertion, TTL: time.Duration(body.TTLSeconds) * time.Second}
	change.After = protectedPathPolicyDigest(workspaceID, name, nil)
	if !del {
		change.After = protectedPathPolicyDigest(workspaceID, name, body.Patterns)
	}
	return change, true
}

// checkProtectedPathPolicy is the base check shared by the challenge and the
// write: nil when the change is based on the stored version.
func checkProtectedPathPolicy(ctx context.Context, queries *db.Queries, workspaceID pgtype.UUID, change protectedPathPolicyChange) (*db.ProtectedPathPolicy, protectedPathPolicyView, error) {
	current, row, err := protectedPathPolicyCurrent(ctx, queries, workspaceID, change.Name)
	if err != nil {
		return nil, current, err
	}
	if current.SHA256 != change.Base {
		return nil, current, protectedPathPolicyStale{current}
	}
	if change.Delete && row == nil {
		return nil, current, errNoStoredPolicy
	}
	return row, current, nil
}

func writeProtectedPathPolicyCheckError(writer http.ResponseWriter, err error) bool {
	var stale protectedPathPolicyStale
	switch {
	case errors.As(err, &stale):
		writeProtectedPathPolicyStale(writer, stale)
	case errors.Is(err, errNoStoredPolicy):
		writeError(writer, http.StatusNotFound, "no stored policy with that name")
	default:
		return false
	}
	return true
}

// ChallengeProtectedPathPolicy opens the person's assertion challenge for one
// write. A base that is no longer current is refused here, so no assertion is
// spent on it.
func (h *Handler) ChallengeProtectedPathPolicy(writer http.ResponseWriter, request *http.Request) {
	userID, member, ok := h.policyWriteCaller(writer, request)
	if !ok {
		return
	}
	change, ok := readProtectedPathPolicyChange(writer, request, member.WorkspaceID, "challenge")
	if !ok {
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
	issued, err := h.Passkeys.IssueProtectedPathPolicyChange(ctx, userID, member.WorkspaceID, change.Name, change.Base, change.After)
	if err != nil {
		writeRevokeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, challengeResponse{
		ChallengeID: uuidToString(issued.ChallengeID), Options: issued.Options, ExpiresAt: issued.ExpiresAt,
	})
}

// SetProtectedPathPolicy replaces one named policy once the person signed that
// exact change. An agent credential, a token and an unsigned session all get a
// refusal: a policy that can be written without a person is no policy.
func (h *Handler) SetProtectedPathPolicy(writer http.ResponseWriter, request *http.Request) {
	h.writeProtectedPathPolicy(writer, request, "put")
}

// DeleteProtectedPathPolicy removes a stored policy once the person signed
// that exact change. The name then serves the initial policy again, so the
// workspace is never left with no protection.
func (h *Handler) DeleteProtectedPathPolicy(writer http.ResponseWriter, request *http.Request) {
	h.writeProtectedPathPolicy(writer, request, "delete")
}

func (h *Handler) writeProtectedPathPolicy(writer http.ResponseWriter, request *http.Request, mode string) {
	userID, member, ok := h.policyWriteCaller(writer, request)
	if !ok {
		return
	}
	change, ok := readProtectedPathPolicyChange(writer, request, member.WorkspaceID, mode)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), decisionActionDeadline)
	defer cancel()
	written, err := h.writeSignedProtectedPathPolicy(ctx, request, userID, member, change, policyWriteHooks{})
	if err != nil {
		if writeProtectedPathPolicyCheckError(writer, err) || failedAudit(writer, request, err, protectedPathPolicyKind(change)) {
			return
		}
		writeRevokeError(writer, err)
		return
	}
	if change.Delete {
		writer.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"name": written.Name, "patterns": written.Patterns, "sha256": change.After})
}

func protectedPathPolicyKind(change protectedPathPolicyChange) string {
	if change.Delete {
		return protectedPathPolicyDeleteKind
	}
	return protectedPathPolicyUpdateKind
}

// policyWriteHooks let a caller join the signed write's two transactions: Check
// runs in the check, after the workspace lock and before the base is compared;
// Done runs in the write, so it commits or rolls back with the policy.
type policyWriteHooks struct {
	Check func(ctx context.Context, queries *db.Queries) error
	Done  func(ctx context.Context, queries *db.Queries) error
}

// writeSignedProtectedPathPolicy verifies the person's assertion over change and
// writes the policy, with its audit row, in one transaction.
func (h *Handler) writeSignedProtectedPathPolicy(
	ctx context.Context, request *http.Request, userID pgtype.UUID, member db.Member, change protectedPathPolicyChange, hooks policyWriteHooks,
) (db.ProtectedPathPolicy, error) {
	kind := protectedPathPolicyKind(change)
	var before *db.ProtectedPathPolicy
	check := func(ctx context.Context, queries *db.Queries) error {
		// One writer at a time: the workspace row serializes every policy write.
		if _, err := queries.GetWorkspaceForUpdate(ctx, member.WorkspaceID); err != nil {
			return err
		}
		if hooks.Check != nil {
			if err := hooks.Check(ctx, queries); err != nil {
				return err
			}
		}
		var err error
		before, _, err = checkProtectedPathPolicy(ctx, queries, member.WorkspaceID, change)
		return err
	}
	var written db.ProtectedPathPolicy
	write := func(ctx context.Context, queries *db.Queries, _ pgtype.UUID) error {
		var beforeFields, afterFields map[string]any
		if before != nil {
			beforeFields = protectedPathPolicyAuditFields(before.Name, before.Patterns)
		}
		if change.Delete {
			row, err := queries.DeleteProtectedPathPolicy(ctx, db.DeleteProtectedPathPolicyParams{WorkspaceID: member.WorkspaceID, Name: change.Name})
			if err != nil {
				return err
			}
			written = row
		} else {
			row, err := queries.UpsertProtectedPathPolicy(ctx, db.UpsertProtectedPathPolicyParams{
				WorkspaceID: member.WorkspaceID, Name: change.Name, Patterns: change.Patterns, UpdatedByMemberID: member.ID,
			})
			if err != nil {
				return err
			}
			written = row
			afterFields = protectedPathPolicyAuditFields(row.Name, row.Patterns)
		}
		if err := h.writeAudit(ctx, queries, request, auditInput{
			Kind: kind, WorkspaceID: member.WorkspaceID, TargetID: member.WorkspaceID, Before: beforeFields, After: afterFields,
		}); err != nil {
			return auditWriteError{err}
		}
		if hooks.Done != nil {
			return hooks.Done(ctx, queries)
		}
		return nil
	}
	err := h.Passkeys.SetProtectedPathPolicy(ctx, userID, member.WorkspaceID, change.Name, change.Base, change.After, change.Assertion, check, write)
	return written, err
}
