package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// recoveryHoldHandoffWrite names the handoff intent of a hold's move to
// `blocked` (CHE-12102).
const recoveryHoldHandoffWrite = "recovery:hold"

type recoveryHoldRequest struct {
	IssueID                pgtype.UUID
	WorkspaceID            pgtype.UUID
	ExistingRecoveryID     pgtype.UUID
	RecoveryTaskID         pgtype.UUID
	Reason                 string
	PreferredOwner         *recoveryTarget
	SourceTerminalTaskID   string
	HeadVector             []recoveryHeadEntry
	AuthorUnion            []string
	IdleSince              time.Time
	EligibilityDeadlineAt  time.Time
	TerminalHoldDueAt      time.Time
	FirstObservedMissingAt time.Time
	QuiescenceAnchorAt     time.Time
	TaskTerminalStatus     string
	TaskCompletedAt        time.Time
	RequireIdleThreshold   bool
	AllowOffMode           bool
	// ProofBound makes the hold valid only while the PR facts still match
	// ProofFingerprint, compared under the workflow locks (CHE-11669).
	ProofBound       bool
	ProofFingerprint string
}

type errRecoverySettlementShortCircuit struct {
	result recoveryResult
}

func (e *errRecoverySettlementShortCircuit) Error() string {
	return "idle guard recovery settlement short-circuit: " + e.result.Outcome
}

// settleRecoveryTasklessHold atomically records a visible taskless terminal
// hold and owner explanation for an otherwise eligible orphan whose dispatch
// was refused, fenced, or terminated without continuation.
func (h *Handler) settleRecoveryTasklessHold(ctx context.Context, req recoveryHoldRequest) (recoveryResult, error) {
	if !req.IssueID.Valid || !req.WorkspaceID.Valid {
		return recoveryResult{}, errors.New("idle guard recovery hold: workspace_id and issue_id required")
	}
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		WorkspaceID: req.WorkspaceID,
		ID:          req.IssueID,
	})
	if err != nil {
		return recoveryResult{}, err
	}

	canMoveBlocked := false
	if issue.Status != issuestatus.Blocked {
		avail, err := statusAvailableToIssue(ctx, h.Queries, issue, issuestatus.Blocked)
		if err != nil {
			return recoveryResult{}, err
		}
		if avail {
			if err := assertIssueStatusStillActive(ctx, h.Queries, issue.WorkspaceID, issuestatus.Blocked); err == nil {
				canMoveBlocked = true
			}
		}
	}

	if canMoveBlocked {
		res, forbidden, err := h.trySettleHoldWithBlockedMove(ctx, issue, req)
		if !forbidden {
			return res, err
		}
		// Reload before falling back to in-place settlement so Revision matches.
		issue, err = h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
			WorkspaceID: req.WorkspaceID,
			ID:          req.IssueID,
		})
		if err != nil {
			return recoveryResult{}, err
		}
	}

	return h.settleHoldInPlace(ctx, issue, req)
}

func (h *Handler) trySettleHoldWithBlockedMove(ctx context.Context, issue db.Issue, req recoveryHoldRequest) (res recoveryResult, exitForbidden bool, err error) {
	var (
		settledRes   recoveryResult
		commentToPub db.Comment
	)
	guard := func(ctx context.Context, q *db.Queries, params *db.UpdateIssueParams) error {
		locked, _, err := revalidateRecoverySettlementInTx(ctx, q, req, &params.ExpectedRevision.Int64)
		if err != nil {
			return err
		}
		out, created, err := h.prepareHoldSettlementInLockedTx(ctx, q, locked, issuestatus.Blocked, req)
		if err != nil {
			return err
		}
		settledRes = out
		if created != nil {
			commentToPub = *created
			current, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{
				ID:          locked.ID,
				WorkspaceID: locked.WorkspaceID,
			})
			if err != nil {
				return err
			}
			params.ExpectedRevision = pgtype.Int8{Int64: current.Revision, Valid: true}
		}
		return nil
	}
	afterWrite := func(ctx context.Context, q *db.Queries, updated db.Issue, activity *db.ActivityLog, _ pgtype.UUID) error {
		finalRes, err := h.commitHoldReceiptInLockedTx(ctx, q, updated, issue.Status, activity, settledRes, req)
		if err != nil {
			return err
		}
		settledRes = finalRes
		return nil
	}

	extra := map[string]any{"recovery_reason": req.Reason}
	moved, _, move, moveErr := h.tryMoveIssueOnEdgeWithRecovery(
		withIssueMoveGuard(ctx, guard),
		issue,
		issuestatus.Blocked,
		edgeSourceIdleGuardRecoveryHold,
		extra,
		true, // CHE-12102: the hold's own edge move starts the blocked handler
		workflowCaller{},
		nil,
		// The durable intent delivers the blocked handler's run exactly once and
		// records a refusal (paused agent, blockers) as a skipped intent, so the
		// sweep never retries it. Not a "watchdog:" write: a transient failure
		// stays retryable by the ordinary handoff sweep.
		&edgeRecoveryHook{afterWrite: afterWrite, intentSeed: &handoffIntentSeed{
			actorType:  "system",
			commentIDs: []pgtype.UUID{},
			write:      recoveryHoldHandoffWrite,
		}},
	)
	var shortCircuit *errRecoverySettlementShortCircuit
	if errors.As(moveErr, &shortCircuit) {
		return shortCircuit.result, false, nil
	}
	if moveErr != nil {
		if isHoldExitForbiddenError(moveErr) {
			return recoveryResult{}, true, nil
		}
		return recoveryResult{}, false, moveErr
	}
	if !moved {
		return recoveryResult{}, false, nil
	}
	h.publishIdleGuardComment(ctx, issue.WorkspaceID, issue.ID, commentToPub)
	if move.IntentID.Valid {
		if _, dispatchErr := h.dispatchHandoffIntent(ctx, move.IntentID); dispatchErr != nil {
			slog.Warn("idle_guard_recovery hold: blocked handler dispatch failed; intent stays pending for the sweep",
				"issue_id", uuidToString(issue.ID), "intent_id", uuidToString(move.IntentID), "error", dispatchErr)
		}
	}
	return settledRes, false, nil
}

func (h *Handler) settleHoldInPlace(ctx context.Context, issue db.Issue, req recoveryHoldRequest) (recoveryResult, error) {
	release, err := h.lockRunBudgetBoundary(ctx, issue.ID)
	if err != nil {
		return recoveryResult{}, fmt.Errorf("run budget boundary: %w", err)
	}
	defer release()

	tx, err := h.beginWakeupWrite(ctx)
	if err != nil {
		return recoveryResult{}, err
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)

	if issue.ProjectID.Valid || issue.WorkflowID.Valid {
		if err := q.LockIssueStatusCatalogShared(ctx, issue.WorkspaceID); err != nil {
			return recoveryResult{}, err
		}
		if issue.ProjectID.Valid {
			if _, err := q.LockProjectForIssueWrite(ctx, db.LockProjectForIssueWriteParams{
				ID:          issue.ProjectID,
				WorkspaceID: issue.WorkspaceID,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return recoveryResult{}, err
			}
		}
	}

	ws, err := q.GetWorkspace(ctx, req.WorkspaceID)
	if err != nil {
		return recoveryResult{}, err
	}
	policy := stepWatchdogPolicyFromSettings(ws.Settings)
	if !req.AllowOffMode && !policy.CanMutate() {
		return recoveryResult{}, errRecoveryProtectedSkip
	}
	locked, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{
		ID:          req.IssueID,
		WorkspaceID: req.WorkspaceID,
	})
	if err != nil {
		return recoveryResult{}, err
	}
	actionsPre, err := q.ListIssueStepWatchdogActionsForUpdate(ctx, locked.ID)
	if err != nil {
		return recoveryResult{}, err
	}
	occPre, err := resolveRecoveryOccurrence(ctx, q, locked)
	if err != nil {
		return recoveryResult{}, err
	}
	if existing := findRecoverRow(actionsPre, req.ExistingRecoveryID, occPre.Key); existing != nil && existing.Outcome == recoveryOutcomeHeld {
		var det recoveryLedgerDetails
		if len(existing.Details) > 0 && json.Unmarshal(existing.Details, &det) == nil && det.TerminalCommentID != "" {
			cid, _ := parseUUIDLoose(det.TerminalCommentID)
			return recoveryResult{
				Outcome:    recoveryOutcomeHeld,
				RecoveryID: existing.ID,
				CommentID:  cid,
				Reason:     det.Reason,
				Status:     locked.Status,
			}, nil
		}
	}

	locked, _, err = revalidateRecoverySettlementInTx(ctx, q, req, nil)
	if err != nil {
		return recoveryResult{}, err
	}
	settledRes, created, err := h.prepareHoldSettlementInLockedTx(ctx, q, locked, locked.Status, req)
	var shortCircuit *errRecoverySettlementShortCircuit
	if errors.As(err, &shortCircuit) {
		return shortCircuit.result, nil
	}
	if err != nil {
		return recoveryResult{}, err
	}
	// Reload in case metadata or comment write bumped revision.
	if created != nil || locked.Status == issuestatus.Blocked {
		locked, err = q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{
			ID:          locked.ID,
			WorkspaceID: locked.WorkspaceID,
		})
		if err != nil {
			return recoveryResult{}, err
		}
	}
	finalRes, err := h.commitHoldReceiptInLockedTx(ctx, q, locked, locked.Status, nil, settledRes, req)
	if err != nil {
		return recoveryResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return recoveryResult{}, fmt.Errorf("commit hold in place: %w", err)
	}
	release()
	if created != nil {
		h.publishIdleGuardComment(ctx, locked.WorkspaceID, locked.ID, *created)
	}
	return finalRes, nil
}

func (h *Handler) prepareHoldSettlementInLockedTx(ctx context.Context, q *db.Queries, locked db.Issue, resultingStatus string, req recoveryHoldRequest) (recoveryResult, *db.Comment, error) {
	actions, err := q.ListIssueStepWatchdogActionsForUpdate(ctx, locked.ID)
	if err != nil {
		return recoveryResult{}, nil, err
	}
	occ, err := resolveRecoveryOccurrence(ctx, q, locked)
	if err != nil {
		return recoveryResult{}, nil, err
	}
	existing := findRecoverRow(actions, req.ExistingRecoveryID, occ.Key)
	if existing != nil {
		var det recoveryLedgerDetails
		if len(existing.Details) > 0 {
			_ = json.Unmarshal(existing.Details, &det)
		}
		if existing.Outcome == recoveryOutcomeHeld && det.TerminalCommentID != "" {
			cid, _ := parseUUIDLoose(det.TerminalCommentID)
			return recoveryResult{}, nil, &errRecoverySettlementShortCircuit{
				result: recoveryResult{
					Outcome:    recoveryOutcomeHeld,
					RecoveryID: existing.ID,
					CommentID:  cid,
					Reason:     det.Reason,
					Status:     locked.Status,
				},
			}
		}
		adopted, ok, err := h.adoptLiveWinnerInTx(ctx, q, locked, *existing, det)
		if err != nil {
			return recoveryResult{}, nil, err
		}
		if ok {
			return recoveryResult{}, nil, &errRecoverySettlementShortCircuit{result: adopted}
		}
	}

	headVector := req.HeadVector
	if headVector == nil {
		headVector, err = sortedOpenPRHeadVector(ctx, q, locked.ID)
		if err != nil {
			return recoveryResult{}, nil, err
		}
	}
	reason := resolveHoldReason(existing, req.Reason)
	owner := resolveHoldOwner(existing, req.PreferredOwner, locked)

	var existingCommentID pgtype.UUID
	var existingDetails recoveryLedgerDetails
	if existing != nil && len(existing.Details) > 0 {
		_ = json.Unmarshal(existing.Details, &existingDetails)
		if existingDetails.TerminalCommentID != "" {
			existingCommentID, _ = parseUUIDLoose(existingDetails.TerminalCommentID)
		}
	}

	var createdComment *db.Comment
	commentID := existingCommentID
	if !commentID.Valid {
		created, err := q.CreateComment(ctx, db.CreateCommentParams{
			ID:          dbid.NewV7(),
			IssueID:     locked.ID,
			WorkspaceID: locked.WorkspaceID,
			AuthorType:  "system",
			AuthorID:    pgtype.UUID{Valid: true},
			Content:     formatRecoveryHoldComment(locked.Status, resultingStatus, owner, reason, headVector),
			Type:        "system",
		})
		if err != nil {
			return recoveryResult{}, nil, err
		}
		c := created.Comment()
		createdComment = &c
		commentID = c.ID
	}

	if resultingStatus == issuestatus.Blocked {
		if _, err := setIssueMetadataValue(ctx, q, locked.WorkspaceID, locked.ID, "blocked_reason", reason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return recoveryResult{}, nil, err
		}
	}

	res := recoveryResult{
		Outcome:   recoveryOutcomeHeld,
		CommentID: commentID,
		Reason:    reason,
		Status:    resultingStatus,
	}
	if existing != nil {
		res.RecoveryID = existing.ID
		res.IntentID, _ = parseUUIDLoose(existingDetails.IntentID)
		res.TaskID, _ = parseUUIDLoose(existingDetails.TaskID)
	}
	return res, createdComment, nil
}

func (h *Handler) commitHoldReceiptInLockedTx(ctx context.Context, q *db.Queries, updated db.Issue, fromStatus string, activity *db.ActivityLog, res recoveryResult, req recoveryHoldRequest) (recoveryResult, error) {
	actions, err := q.ListIssueStepWatchdogActionsForUpdate(ctx, updated.ID)
	if err != nil {
		return recoveryResult{}, err
	}
	occ, err := resolveRecoveryOccurrence(ctx, q, updated)
	if err != nil {
		return recoveryResult{}, err
	}
	headVector := req.HeadVector
	if headVector == nil {
		headVector, err = sortedOpenPRHeadVector(ctx, q, updated.ID)
		if err != nil {
			return recoveryResult{}, err
		}
	}
	assessment := assessRecoveryLedger(actions, occ.Key, headVector)
	existing := findRecoverRow(actions, req.ExistingRecoveryID, occ.Key)

	now := time.Now().UTC()
	firstRefusedAt := now.Format(time.RFC3339Nano)
	deadline := req.EligibilityDeadlineAt
	if deadline.IsZero() {
		deadline = now.Add(time.Minute)
	}
	deadlineStr := deadline.UTC().Format(time.RFC3339Nano)

	authorUnion := req.AuthorUnion
	if len(authorUnion) == 0 {
		authorUnion = resolveAuthorUnion(ctx, q, updated)
	}
	sourceTaskID := req.SourceTerminalTaskID
	if sourceTaskID == "" {
		sourceTaskID = resolveRecoverySourceTaskID(ctx, q, updated.ID)
	}

	var details recoveryLedgerDetails
	if existing != nil && len(existing.Details) > 0 {
		_ = json.Unmarshal(existing.Details, &details)
	}
	if details.FirstRefusedAt != "" {
		firstRefusedAt = details.FirstRefusedAt
	}
	if details.EligibilityDeadlineAt != "" {
		deadlineStr = details.EligibilityDeadlineAt
	}
	if details.OriginalOccurrence == "" {
		details.OriginalOccurrence = occ.Key
	}
	if details.SourceOccurrence == "" {
		details.SourceOccurrence = occ.Key
	}
	if details.PredecessorOccurrence == "" {
		details.PredecessorOccurrence = assessment.PredecessorOccurrence
	}
	if details.Provenance == "" {
		details.Provenance = occ.Provenance
	}
	if details.SourceTerminalTaskID == "" {
		details.SourceTerminalTaskID = sourceTaskID
	}
	if len(details.AuthorUnion) == 0 {
		details.AuthorUnion = authorUnion
	}
	details.Protocol = idleGuardRecoveryProtocol
	details.State = recoveryOutcomeHeld
	details.OccurrenceKey = occ.Key
	details.CurrentOccurrence = occ.Key
	details.HeadVector = headVector
	details.Reason = res.Reason
	details.Owner = resolveHoldOwner(existing, req.PreferredOwner, updated)
	details.ResultingStatus = updated.Status
	details.TerminalCommentID = util.UUIDToString(res.CommentID)
	details.FirstRefusedAt = firstRefusedAt
	details.EligibilityDeadlineAt = deadlineStr
	details.TerminalOutcome = recoveryOutcomeHeld
	details.SettledAt = now.Format(time.RFC3339Nano)
	if req.TaskTerminalStatus != "" && details.TaskTerminalStatus == "" {
		details.TaskTerminalStatus = req.TaskTerminalStatus
	}
	if !req.TaskCompletedAt.IsZero() && details.TaskCompletedAt == "" {
		details.TaskCompletedAt = req.TaskCompletedAt.UTC().Format(time.RFC3339Nano)
	}
	if !req.FirstObservedMissingAt.IsZero() && details.FirstObservedMissingAt == "" {
		details.FirstObservedMissingAt = req.FirstObservedMissingAt.UTC().Format(time.RFC3339Nano)
	}
	if !req.QuiescenceAnchorAt.IsZero() && details.QuiescenceAnchorAt == "" {
		details.QuiescenceAnchorAt = req.QuiescenceAnchorAt.UTC().Format(time.RFC3339Nano)
	}
	if !req.TerminalHoldDueAt.IsZero() && details.TerminalHoldDueAt == "" {
		details.TerminalHoldDueAt = req.TerminalHoldDueAt.UTC().Format(time.RFC3339Nano)
	}
	if !req.IdleSince.IsZero() && details.OrdinaryProgressAnchor == "" {
		details.OrdinaryProgressAnchor = req.IdleSince.UTC().Format(time.RFC3339Nano)
	}
	if activity != nil && details.StatusActivityID == "" {
		details.StatusActivityID = util.UUIDToString(activity.ID)
	}

	rawDetails, err := json.Marshal(details)
	if err != nil {
		return recoveryResult{}, err
	}

	var saved db.IssueStepWatchdogAction
	if existing != nil {
		saved, err = q.UpdateStepWatchdogRecovery(ctx, db.UpdateStepWatchdogRecoveryParams{
			ID:      existing.ID,
			Outcome: recoveryOutcomeHeld,
			Details: rawDetails,
		})
	} else {
		saved, err = q.ClaimStepWatchdogRecovery(ctx, db.ClaimStepWatchdogRecoveryParams{
			ID:            dbid.NewV7(),
			WorkspaceID:   updated.WorkspaceID,
			IssueID:       updated.ID,
			OccurrenceKey: occ.Key,
			Outcome:       recoveryOutcomeHeld,
			Details:       rawDetails,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			lockedRow, lockErr := q.LockStepWatchdogRecoveryByOccurrence(ctx, db.LockStepWatchdogRecoveryByOccurrenceParams{
				IssueID:       updated.ID,
				OccurrenceKey: occ.Key,
			})
			if lockErr != nil {
				return recoveryResult{}, lockErr
			}
			saved, err = q.UpdateStepWatchdogRecovery(ctx, db.UpdateStepWatchdogRecoveryParams{
				ID:      lockedRow.ID,
				Outcome: recoveryOutcomeHeld,
				Details: rawDetails,
			})
		}
	}
	if err != nil {
		return recoveryResult{}, err
	}
	res.RecoveryID = saved.ID
	res.Status = updated.Status
	taskUUID, _ := parseUUIDLoose(details.TaskID)
	if err := writeRecoveryIdleGuardProjection(ctx, q, updated, fromStatus, req.IdleSince, res.CommentID, taskUUID); err != nil {
		return recoveryResult{}, err
	}
	return res, nil
}

func (h *Handler) adoptLiveWinnerInTx(ctx context.Context, q *db.Queries, locked db.Issue, existing db.IssueStepWatchdogAction, det recoveryLedgerDetails) (recoveryResult, bool, error) {
	if det.IntentID != "" {
		intentID, err := parseUUIDLoose(det.IntentID)
		if err == nil && intentID.Valid {
			intent, gerr := q.GetHandoffDispatch(ctx, intentID)
			if gerr == nil && intent.State == handoffPending {
				return recoveryResult{
					Outcome:    existing.Outcome,
					RecoveryID: existing.ID,
					IntentID:   intent.ID,
					Reason:     det.Reason,
					Status:     locked.Status,
				}, true, nil
			}
			if gerr == nil && intent.State == handoffDispatched && det.TaskID == "" {
				taskID := intent.TaskID
				if !taskID.Valid {
					taskID, _ = q.GetTaskByHandoffDispatch(ctx, intent.ID)
				}
				if taskID.Valid {
					if task, terr := q.GetAgentTask(ctx, taskID); terr == nil && isRecoveryActiveTaskStatus(task.Status) {
						return recoveryResult{
							Outcome:    recoveryOutcomeMonitoringTask,
							RecoveryID: existing.ID,
							IntentID:   intent.ID,
							TaskID:     task.ID,
							Reason:     det.Reason,
							Status:     locked.Status,
						}, true, nil
					}
				}
			}
		}
	}
	if det.TaskID != "" {
		taskID, err := parseUUIDLoose(det.TaskID)
		if err == nil && taskID.Valid {
			task, terr := q.GetAgentTask(ctx, taskID)
			if terr == nil && isRecoveryActiveTaskStatus(task.Status) {
				intentID, _ := parseUUIDLoose(det.IntentID)
				return recoveryResult{
					Outcome:    recoveryOutcomeMonitoringTask,
					RecoveryID: existing.ID,
					IntentID:   intentID,
					TaskID:     task.ID,
					Reason:     det.Reason,
					Status:     locked.Status,
				}, true, nil
			}
		}
	}
	return recoveryResult{}, false, nil
}

func isRecoveryActiveTaskStatus(status string) bool {
	switch status {
	case "queued", "dispatched", "running", "waiting_local_directory", "deferred":
		return true
	}
	return false
}

func findRecoverRow(actions []db.IssueStepWatchdogAction, existingID pgtype.UUID, occKey string) *db.IssueStepWatchdogAction {
	for i := range actions {
		if actions[i].Action != "recover" {
			continue
		}
		if existingID.Valid && actions[i].ID == existingID {
			copyRow := actions[i]
			return &copyRow
		}
	}
	for i := range actions {
		if actions[i].Action == "recover" && actions[i].OccurrenceKey == occKey {
			copyRow := actions[i]
			return &copyRow
		}
	}
	return nil
}

func resolveHoldReason(existing *db.IssueStepWatchdogAction, incoming string) string {
	if existing != nil && existing.Outcome == recoveryOutcomeHeld && len(existing.Details) > 0 {
		var det recoveryLedgerDetails
		if json.Unmarshal(existing.Details, &det) == nil && det.Reason != "" {
			return det.Reason
		}
	}
	if incoming != "" {
		return incoming
	}
	return recoveryReasonNoContinuation
}

func resolveHoldOwner(existing *db.IssueStepWatchdogAction, preferred *recoveryTarget, issue db.Issue) *recoveryTarget {
	if existing != nil && len(existing.Details) > 0 {
		var det recoveryLedgerDetails
		if json.Unmarshal(existing.Details, &det) == nil && det.Owner != nil && det.Owner.ID != "" {
			return det.Owner
		}
	}
	if preferred != nil && preferred.ID != "" {
		return preferred
	}
	return recoveryTargetFromIssue(issue)
}

func isHoldExitForbiddenError(err error) bool {
	var notIn *issueworkflow.NotInWorkflowError
	var notAllowed *issueworkflow.MoveNotAllowedError
	var entryGate *EntryGateError
	var answered *reviewHeadAnsweredError
	return errors.As(err, &notIn) ||
		errors.As(err, &notAllowed) ||
		errors.As(err, &entryGate) ||
		errors.Is(err, errIssueStatusArchivedRace) ||
		errors.Is(err, issuestatus.ErrUnknownStatus) ||
		errors.As(err, &answered)
}

func formatRecoveryHoldComment(fromStatus, toStatus string, owner *recoveryTarget, reason string, hv []recoveryHeadEntry) string {
	ownerLabel := "unassigned"
	if owner != nil && owner.Type != "" && owner.ID != "" {
		ownerLabel = owner.Type + ":" + owner.ID
	}
	transition := fromStatus + " (held in status)"
	if toStatus != "" && toStatus != fromStatus {
		transition = fromStatus + " -> " + toStatus
	}
	return fmt.Sprintf("Continuation recovery hold: %s, owner %s, reason=%s, prs=%s.",
		transition, ownerLabel, reason, formatRecoveryHeadVector(hv))
}
