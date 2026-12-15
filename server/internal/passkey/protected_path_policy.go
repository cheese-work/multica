package passkey

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// PurposeProtectedPathPolicy signs one write of a named protected-path policy:
// a replace or a delete (CHE-13171).
const PurposeProtectedPathPolicy Purpose = "protected_path_policy_change"

// protectedPathPolicyChallenge is sha256("protected_path_policy_change" ||
// workspace id || policy name || digest of the policy before || digest of the
// policy after || nonce). Each field is length-prefixed, so a name cannot bleed
// into a digest. The signature names the workspace, the policy, the version it
// edits and the exact policy it writes.
func protectedPathPolicyChallenge(workspaceID pgtype.UUID, name, baseSHA256, afterSHA256 string, nonce []byte) []byte {
	hash := sha256.New()
	hash.Write([]byte(PurposeProtectedPathPolicy))
	hash.Write(workspaceID.Bytes[:])
	for _, field := range []string{name, baseSHA256, afterSHA256} {
		hash.Write([]byte{byte(len(field) >> 8), byte(len(field))})
		hash.Write([]byte(field))
	}
	hash.Write(nonce)
	return hash.Sum(nil)
}

// IssueProtectedPathPolicyChange opens the person's assertion challenge for
// writing the policy `name` whose digest becomes afterSHA256 over the version
// whose digest is baseSHA256.
func (service *Service) IssueProtectedPathPolicyChange(ctx context.Context, userID, workspaceID pgtype.UUID, name, baseSHA256, afterSHA256 string) (Issued, error) {
	usable, err := service.Queries.ListUsablePasskeys(ctx, userID)
	if err != nil {
		return Issued{}, err
	}
	return service.issueAssertion(ctx, userID, PurposeProtectedPathPolicy, workspaceID, usable, func(nonce []byte) []byte {
		return protectedPathPolicyChallenge(workspaceID, name, baseSHA256, afterSHA256, nonce)
	})
}

// SetProtectedPathPolicy runs write once the person signed this exact change.
// check runs first, in the same transaction, and a refusal from it (a stale
// base) leaves the challenge unused. A sign-count regression marks the signing
// credential suspect, outside the aborted transaction.
func (service *Service) SetProtectedPathPolicy(
	ctx context.Context, userID, workspaceID pgtype.UUID, name, baseSHA256, afterSHA256 string, assertion json.RawMessage,
	check func(ctx context.Context, queries *db.Queries) error,
	write func(ctx context.Context, queries *db.Queries, signer pgtype.UUID) error,
) error {
	tx, err := service.Tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	queries := db.New(tx)
	if err := check(ctx, queries); err != nil {
		return err
	}
	challengeID, credential, err := parseEnvelope(assertion)
	if err != nil {
		return err
	}
	signer, err := service.verifyAssertion(ctx, queries, verification{
		UserID: userID, Purpose: PurposeProtectedPathPolicy, SubjectID: workspaceID, ChallengeID: challengeID, Credential: credential,
		Expect: func(nonce []byte) []byte {
			return protectedPathPolicyChallenge(workspaceID, name, baseSHA256, afterSHA256, nonce)
		},
	})
	if err != nil {
		return service.abortAssertion(ctx, tx, err)
	}
	if err := write(ctx, queries, signer); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
