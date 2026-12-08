package handler

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The receipt lives in issue_idle_guard, never in issue.metadata (CHE-3947):
// metadata holds only primitive values, and an object there stops the issue
// from opening in the client.

func readIdleGuardReceipt(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID) (idleGuardReceipt, bool, error) {
	row, err := q.GetIssueIdleGuard(ctx, db.GetIssueIdleGuardParams{WorkspaceID: workspaceID, IssueID: issueID})
	if errors.Is(err, pgx.ErrNoRows) {
		return idleGuardReceipt{}, false, nil
	}
	if err != nil {
		return idleGuardReceipt{}, false, err
	}
	return idleGuardReceiptFromRow(row), true, nil
}

// idleGuardNotifiedKey is the one primitive left in issue.metadata: the status
// the guard moved the issue to and told its leader about. The continuation
// watchdog (multica-dotfiles) reads it to leave such an issue alone.
const idleGuardNotifiedKey = "idle_guard_notified_to"

func writeIdleGuardReceipt(ctx context.Context, q *db.Queries, issue db.Issue, receipt idleGuardReceipt) error {
	alertID, _ := parseUUIDLoose(receipt.AlertID)
	commentID, _ := parseUUIDLoose(receipt.CommentID)
	if err := q.UpsertIssueIdleGuard(ctx, db.UpsertIssueIdleGuardParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, State: receipt.State, Kind: receipt.Kind,
		FromStatus: receipt.From, ToStatus: receipt.To,
		IdleSince: idleGuardTime(receipt.IdleSince), MovedAt: idleGuardTime(receipt.MovedAt),
		Attempts: int32(receipt.Attempts), AlertID: alertID, CommentID: commentID, Error: receipt.Error,
		AlertAttempts: int32(receipt.AlertAttempts), AlertAt: idleGuardTime(receipt.AlertAt), AlertError: receipt.AlertError,
	}); err != nil {
		return err
	}
	if receipt.State != idleGuardNotified || receipt.To == "" {
		return clearIdleGuardNotified(ctx, q, issue)
	}
	_, err := setIssueMetadataValue(ctx, q, issue.WorkspaceID, issue.ID, idleGuardNotifiedKey, receipt.To)
	if errors.Is(err, pgx.ErrNoRows) { // the value is already set
		return nil
	}
	return err
}

// writeRecoveryIdleGuardProjection projects a recovery claim or hold into
// issue_idle_guard ('resumed', non-null moved_at, to_status = resulting status,
// durable comment_id, and alert_id = NULL when taskless) and sets primitive
// idle_guard_notified_to so legacy scans and external readers stay suppressed
// across mode=off and predecessor-binary rollbacks. For recovery-owned settled
// receipts, idle_guard_notified_to means a settled, explained episode, not proof
// of a leader-alert task. Existing legacy settled holds are never overwritten.
func writeRecoveryIdleGuardProjection(ctx context.Context, q *db.Queries, issue db.Issue, fromStatus string, idleSince time.Time, commentID, taskID pgtype.UUID) error {
	prior, exists, err := readIdleGuardReceipt(ctx, q, issue.WorkspaceID, issue.ID)
	if err != nil {
		return err
	}
	if exists && isLegacySettledIdleGuardHold(prior, issue.Status) {
		return nil
	}
	idleStr := prior.IdleSince
	if !idleSince.IsZero() {
		idleStr = idleSince.UTC().Format(time.RFC3339Nano)
	}
	if idleStr == "" {
		idleStr = time.Now().UTC().Format(time.RFC3339Nano)
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if err := q.UpsertIssueIdleGuard(ctx, db.UpsertIssueIdleGuardParams{
		IssueID:     issue.ID,
		WorkspaceID: issue.WorkspaceID,
		State:       idleGuardResumed,
		Kind:        idleGuardKindNoContinuation,
		FromStatus:  fromStatus,
		ToStatus:    issue.Status,
		IdleSince:   idleGuardTime(idleStr),
		MovedAt:     idleGuardTime(nowStr),
		Attempts:    0,
		AlertID:     taskID, // NULL unless a real recovery task exists
		CommentID:   commentID,
		Error:       "",
	}); err != nil {
		return err
	}
	if issue.Status == "" {
		return nil
	}
	_, err = setIssueMetadataValue(ctx, q, issue.WorkspaceID, issue.ID, idleGuardNotifiedKey, issue.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func isLegacySettledIdleGuardHold(prior idleGuardReceipt, status string) bool {
	if prior.State == idleGuardNotified && prior.To == status && prior.MovedAt != "" {
		return true
	}
	if prior.State == idleGuardGaveUp && ((prior.To == status && prior.MovedAt != "") || (prior.From == status && prior.MovedAt == "")) {
		return true
	}
	return false
}

// Keep unused util import satisfied even when AlertID formatting stays UUID-typed.
var _ = util.UUIDToString

// deleteIdleGuardReceipt ends the episode: the row and the watchdog signal go together.
func deleteIdleGuardReceipt(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID) error {
	if err := q.DeleteIssueIdleGuard(ctx, db.DeleteIssueIdleGuardParams{WorkspaceID: workspaceID, IssueID: issueID}); err != nil {
		return err
	}
	return clearIdleGuardNotified(ctx, q, db.Issue{WorkspaceID: workspaceID, ID: issueID})
}

func clearIdleGuardNotified(ctx context.Context, q *db.Queries, issue db.Issue) error {
	_, err := q.DeleteIssueMetadataKey(ctx, db.DeleteIssueMetadataKeyParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID, Key: idleGuardNotifiedKey})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func idleGuardReceiptFromRow(row db.IssueIdleGuard) idleGuardReceipt {
	receipt := idleGuardReceipt{
		State: row.State, Kind: row.Kind, From: row.FromStatus, To: row.ToStatus,
		IdleSince: idleGuardStamp(row.IdleSince, time.RFC3339Nano), MovedAt: idleGuardStamp(row.MovedAt, time.RFC3339),
		Attempts: int(row.Attempts), Error: row.Error,
		AlertAttempts: int(row.AlertAttempts), AlertAt: idleGuardStamp(row.AlertAt, time.RFC3339Nano), AlertError: row.AlertError,
	}
	if row.AlertID.Valid {
		receipt.AlertID = uuidToString(row.AlertID)
	}
	if row.CommentID.Valid {
		receipt.CommentID = uuidToString(row.CommentID)
	}
	return receipt
}

// idleGuardStamp formats a stored time; an unset time is the empty string.
func idleGuardStamp(at pgtype.Timestamptz, layout string) string {
	if !at.Valid {
		return ""
	}
	return at.Time.UTC().Format(layout)
}

// idleGuardTime parses a receipt time; the empty string stays NULL.
func idleGuardTime(exact string) pgtype.Timestamptz {
	at, err := time.Parse(time.RFC3339Nano, exact)
	return pgtype.Timestamptz{Time: at, Valid: err == nil}
}
