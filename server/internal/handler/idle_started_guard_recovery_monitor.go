package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type recoveryPRProofStatus int

const (
	recoveryProofOK recoveryPRProofStatus = iota
	recoveryProofPending
	recoveryProofRed
	recoveryProofUnavailable
)

func revalidateRecoverySettlementInTx(ctx context.Context, q *db.Queries, req recoveryHoldRequest, expectedRevision *int64) (db.Issue, stepWatchdogPolicy, error) {
	locked, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{
		ID:          req.IssueID,
		WorkspaceID: req.WorkspaceID,
	})
	if err != nil {
		return db.Issue{}, stepWatchdogPolicy{}, err
	}
	if expectedRevision != nil && locked.Revision != *expectedRevision {
		return db.Issue{}, stepWatchdogPolicy{}, fmt.Errorf("idle guard recovery: issue changed since read: %w", pgx.ErrNoRows)
	}
	ws, err := q.GetWorkspace(ctx, req.WorkspaceID)
	if err != nil {
		return db.Issue{}, stepWatchdogPolicy{}, err
	}
	policy := stepWatchdogPolicyFromSettings(ws.Settings)
	if !req.AllowOffMode && !policy.CanMutate() {
		return db.Issue{}, policy, errRecoveryProtectedSkip
	}
	inScope, err := stepWatchdogAgentStepScope(ctx, q, locked)
	if err != nil {
		return db.Issue{}, policy, err
	}
	if !inScope {
		return db.Issue{}, policy, errRecoveryProtectedSkip
	}

	if req.ProofBound {
		fingerprint, err := currentRecoveryProofFingerprint(ctx, q, locked.ID)
		if err != nil {
			return db.Issue{}, policy, err
		}
		if fingerprint != req.ProofFingerprint {
			return db.Issue{}, policy, errRecoveryPlanStale
		}
	}

	var existing *db.IssueStepWatchdogAction
	actions, err := q.ListIssueStepWatchdogActionsForUpdate(ctx, locked.ID)
	if err != nil {
		return db.Issue{}, policy, err
	}
	occ, err := resolveRecoveryOccurrence(ctx, q, locked)
	if err != nil {
		return db.Issue{}, policy, err
	}
	if !req.RequireIdleThreshold {
		existing = findRecoverRow(actions, req.ExistingRecoveryID, occ.Key)
		if existing != nil && existing.OccurrenceKey != occ.Key {
			return db.Issue{}, policy, errRecoveryProtectedSkip
		}
	}

	var (
		afterTS    time.Time
		recTaskID  pgtype.UUID
		recAgentID pgtype.UUID
		recStarted pgtype.Timestamptz
		recEnded   pgtype.Timestamptz
	)
	if !req.RequireIdleThreshold && existing != nil && existing.CreatedAt.Valid {
		afterTS = existing.CreatedAt.Time
	}
	if req.RecoveryTaskID.Valid {
		recTaskID = req.RecoveryTaskID
		if task, terr := q.GetAgentTask(ctx, req.RecoveryTaskID); terr == nil {
			recAgentID = task.AgentID
			recStarted = task.StartedAt
			recEnded = task.CompletedAt
		}
	} else if existing != nil && len(existing.Details) > 0 {
		var det recoveryLedgerDetails
		if json.Unmarshal(existing.Details, &det) == nil && det.TaskID != "" {
			if tid, perr := parseUUIDLoose(det.TaskID); perr == nil && tid.Valid {
				recTaskID = tid
				if task, terr := q.GetAgentTask(ctx, tid); terr == nil {
					recAgentID = task.AgentID
					recStarted = task.StartedAt
					recEnded = task.CompletedAt
				}
			}
		}
	}

	cont, err := q.GetRecoveryContinuationState(ctx, db.GetRecoveryContinuationStateParams{
		StopPrefix:              cheeseStopPrefix + "%",
		AfterTs:                 pgtype.Timestamptz{Time: afterTS, Valid: true},
		RecoveryAgentID:         recAgentID,
		RecoveryTaskStartedAt:   recStarted,
		RecoveryTaskCompletedAt: recEnded,
		IssueID:                 locked.ID,
		RecoveryTaskID:          recTaskID,
	})
	if err != nil {
		return db.Issue{}, policy, err
	}
	if cont.HasActiveTask || cont.HasLiveWakeup || cont.HasHumanWait || cont.HasOpenChild ||
		cont.HasPendingPr || cont.HasOpenDecision || cont.ProjectStopped || cont.SelfOrParentStopped {
		return db.Issue{}, policy, errRecoveryProtectedSkip
	}
	now := time.Now().UTC()
	if req.RequireIdleThreshold {
		if cont.LastOrdinaryProgressAt.Valid && cont.LastOrdinaryProgressAt.Time.Add(policy.Threshold()).After(now) {
			return db.Issue{}, policy, errRecoveryProtectedSkip
		}
	} else {
		if cont.LastOrdinaryProgressAt.Valid && cont.LastOrdinaryProgressAt.Time.Add(policy.Threshold()).After(now) {
			return db.Issue{}, policy, errRecoveryProtectedSkip
		}
		if !req.QuiescenceAnchorAt.IsZero() && req.QuiescenceAnchorAt.After(now) {
			return db.Issue{}, policy, errRecoveryProtectedSkip
		}
	}
	return locked, policy, nil
}

func (h *Handler) sweepRecoveryHandoffIntents(ctx context.Context, now time.Time) {
	for ctx.Err() == nil {
		claimed, err := h.Queries.ClaimDueRecoveryHandoffDispatches(ctx, db.ClaimDueRecoveryHandoffDispatchesParams{
			Now:       pgtype.Timestamptz{Time: now, Valid: true},
			BatchSize: handoffSweepBatch,
		})
		if err != nil {
			slog.Warn("recovery intent sweep: claim failed", "error", err)
			return
		}
		if len(claimed) == 0 {
			return
		}
		for _, intent := range claimed {
			if ctx.Err() != nil {
				return
			}
			h.processRecoveryPendingIntent(ctx, intent, now)
		}
		if len(claimed) < handoffSweepBatch {
			return
		}
	}
}

func (h *Handler) processRecoveryPendingIntent(ctx context.Context, intent db.IssueHandoffDispatch, now time.Time) {
	if taskID, err := h.Queries.GetTaskByHandoffDispatch(ctx, intent.ID); err == nil && taskID.Valid {
		settled, derr := h.dispatchHandoffIntentOpt(ctx, intent.ID, true)
		if derr == nil && settled.State == handoffDispatched && settled.TaskID.Valid {
			if recRow, rerr := h.Queries.GetStepWatchdogRecoveryByIntentID(ctx, db.GetStepWatchdogRecoveryByIntentIDParams{
				IssueID:  intent.IssueID,
				IntentID: util.UUIDToString(intent.ID),
			}); rerr == nil {
				_ = h.linkRecoveryMonitoringTask(ctx, intent.IssueID, recRow.ID, settled.TaskID)
			}
		}
		return
	}

	recRow, hasRec := h.findRecoveryRowForIntent(ctx, intent)
	var det recoveryLedgerDetails
	if hasRec && len(recRow.Details) > 0 {
		_ = json.Unmarshal(recRow.Details, &det)
	}
	if hasRec && (recRow.Outcome == recoveryOutcomeHeld || recRow.Outcome == recoveryOutcomeSuperseded) {
		h.skipHandoffIntent(ctx, intent.ID, "already_settled")
		return
	}

	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		WorkspaceID: intent.WorkspaceID,
		ID:          intent.IssueID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		h.skipHandoffIntent(ctx, intent.ID, "issue_not_found")
		if hasRec {
			_ = h.supersedeRecoveryMonitor(ctx, recRow, det, "issue_not_found", "")
		}
		return
	}
	if err != nil {
		return
	}

	cat := issuestatus.Category(ctx, h.Queries, issue.WorkspaceID, issue.Status)
	if cat == issuestatus.CategoryDone || cat == issuestatus.CategoryClosed {
		h.skipHandoffIntent(ctx, intent.ID, "issue_terminal")
		if hasRec {
			_ = h.supersedeRecoveryMonitor(ctx, recRow, det, "issue_terminal", "")
		}
		return
	}

	occ, err := resolveRecoveryOccurrence(ctx, h.Queries, issue)
	if err != nil {
		return
	}
	if hasRec && occ.Key != recRow.OccurrenceKey {
		h.skipHandoffIntent(ctx, intent.ID, "superseded")
		_ = h.supersedeRecoveryMonitor(ctx, recRow, det, "superseded_ordinary_status_change", util.UUIDToString(occ.ActivityID))
		return
	}

	superseded, err := h.Queries.HandoffDispatchSuperseded(ctx, db.HandoffDispatchSupersededParams{
		IssueID:         intent.IssueID,
		TargetType:      intent.TargetType,
		TargetID:        intent.TargetID,
		StatusHistoryID: intent.StatusHistoryID,
		CreatedAt:       intent.CreatedAt,
	})
	if err != nil {
		return
	}
	if superseded.Bool {
		h.skipHandoffIntent(ctx, intent.ID, "superseded")
		if hasRec {
			_ = h.supersedeRecoveryMonitor(ctx, recRow, det, "superseded", "")
		}
		return
	}

	ws, err := h.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return
	}
	policy := stepWatchdogPolicyFromSettings(ws.Settings)
	if !policy.CanMutate() {
		h.skipHandoffIntent(ctx, intent.ID, "mode_off")
		if hasRec {
			_ = h.supersedeRecoveryMonitor(ctx, recRow, det, "mode_off", "")
		}
		return
	}

	inScope, err := stepWatchdogAgentStepScope(ctx, h.Queries, issue)
	if err != nil {
		return
	}
	if !inScope {
		h.skipHandoffIntent(ctx, intent.ID, "stopped")
		if hasRec {
			_ = h.supersedeRecoveryMonitor(ctx, recRow, det, "stopped", "")
		}
		return
	}

	var afterTS time.Time
	if hasRec && recRow.CreatedAt.Valid {
		afterTS = recRow.CreatedAt.Time
	}
	cont, err := h.Queries.GetRecoveryContinuationState(ctx, db.GetRecoveryContinuationStateParams{
		StopPrefix: cheeseStopPrefix + "%",
		AfterTs:    pgtype.Timestamptz{Time: afterTS, Valid: true},
		IssueID:    issue.ID,
	})
	if err != nil {
		return
	}
	if cont.ProjectStopped || cont.SelfOrParentStopped {
		h.skipHandoffIntent(ctx, intent.ID, "stopped")
		if hasRec {
			_ = h.supersedeRecoveryMonitor(ctx, recRow, det, "stopped", "")
		}
		return
	}
	if cont.HasLiveWakeup || cont.HasHumanWait || cont.HasOpenChild || cont.HasPendingPr || cont.HasOpenDecision ||
		(cont.LastOrdinaryProgressAt.Valid && cont.LastOrdinaryProgressAt.Time.Add(policy.Threshold()).After(now)) {
		h.skipHandoffIntent(ctx, intent.ID, "protected_continuation")
		if hasRec {
			det.ActiveContinuationObserved = true
			det.Reason = "protected_continuation"
			_ = h.persistRecoveryDetails(ctx, recRow.ID, issue.ID, det)
		}
		return
	}

	headVector, err := sortedOpenPRHeadVector(ctx, h.Queries, issue.ID)
	if err != nil {
		return
	}
	if hasRec && len(det.HeadVector) > 0 && !slices.Equal(det.HeadVector, headVector) {
		h.skipHandoffIntent(ctx, intent.ID, "head_changed")
		_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:            issue.ID,
			WorkspaceID:        issue.WorkspaceID,
			ExistingRecoveryID: recRow.ID,
			Reason:             "recovery-head-changed-before-delivery",
			PreferredOwner:     det.Owner,
			HeadVector:         headVector,
		})
		return
	}

	proofStatus := h.evaluateRecoveryPRProof(ctx, issue, recRow, hasRec, &det, now)
	switch proofStatus {
	case recoveryProofPending:
		h.skipHandoffIntent(ctx, intent.ID, "protected_continuation")
		if hasRec {
			det.ActiveContinuationObserved = true
			det.Reason = "protected_continuation"
			_ = h.persistRecoveryDetails(ctx, recRow.ID, issue.ID, det)
		}
		return
	case recoveryProofUnavailable:
		h.skipHandoffIntent(ctx, intent.ID, recoveryReasonProofUnavailable)
		var recID pgtype.UUID
		if hasRec {
			recID = recRow.ID
		}
		_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			ExistingRecoveryID:    recID,
			Reason:                recoveryReasonProofUnavailable,
			PreferredOwner:        det.Owner,
			HeadVector:            headVector,
			EligibilityDeadlineAt: intent.CreatedAt.Time.Add(recoveryTransportDeadline),
		})
		return
	}

	deliveryDeadline := intent.CreatedAt.Time.Add(recoveryTransportDeadline)
	if det.DeliveryDeadlineAt != "" {
		if parsed, perr := time.Parse(time.RFC3339Nano, det.DeliveryDeadlineAt); perr == nil && parsed.Before(deliveryDeadline) {
			deliveryDeadline = parsed
		}
	}

	targetUsable := h.recoveryTargetUsable(ctx, issue.WorkspaceID, intent.TargetType, intent.TargetID)
	if !targetUsable {
		h.skipHandoffIntent(ctx, intent.ID, recoveryReasonMissingHandler)
		var recID pgtype.UUID
		if hasRec {
			recID = recRow.ID
		}
		_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			ExistingRecoveryID:    recID,
			Reason:                recoveryReasonMissingHandler,
			PreferredOwner:        &recoveryTarget{Type: intent.TargetType, ID: uuidToString(intent.TargetID)},
			HeadVector:            headVector,
			EligibilityDeadlineAt: deliveryDeadline,
		})
		return
	}

	if !now.Before(deliveryDeadline) {
		_, _ = h.Queries.SettleHandoffDispatch(ctx, db.SettleHandoffDispatchParams{
			ID:         intent.ID,
			State:      handoffFailed,
			SkipReason: pgtype.Text{String: "recovery_deadline_expired", Valid: true},
		})
		var recID pgtype.UUID
		if hasRec {
			recID = recRow.ID
		}
		_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
			IssueID:               issue.ID,
			WorkspaceID:           issue.WorkspaceID,
			ExistingRecoveryID:    recID,
			Reason:                admissionRefusalReason("recovery_deadline_expired"),
			PreferredOwner:        &recoveryTarget{Type: intent.TargetType, ID: uuidToString(intent.TargetID)},
			HeadVector:            headVector,
			EligibilityDeadlineAt: deliveryDeadline,
		})
		return
	}

	settled, dispatchErr := h.dispatchHandoffIntentOpt(ctx, intent.ID, true)
	if dispatchErr != nil {
		slog.Warn("recovery intent sweep: dispatch failed", "intent_id", util.UUIDToString(intent.ID), "error", dispatchErr)
		if !now.Before(deliveryDeadline) {
			_, _ = h.Queries.SettleHandoffDispatch(ctx, db.SettleHandoffDispatchParams{
				ID:         intent.ID,
				State:      handoffFailed,
				SkipReason: pgtype.Text{String: "recovery_deadline_expired", Valid: true},
			})
			var recID pgtype.UUID
			if hasRec {
				recID = recRow.ID
			}
			_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
				IssueID:               issue.ID,
				WorkspaceID:           issue.WorkspaceID,
				ExistingRecoveryID:    recID,
				Reason:                admissionRefusalReason("recovery_deadline_expired"),
				PreferredOwner:        &recoveryTarget{Type: intent.TargetType, ID: uuidToString(intent.TargetID)},
				HeadVector:            headVector,
				EligibilityDeadlineAt: deliveryDeadline,
			})
		}
		return
	}

	if settled.State == handoffDispatched && settled.TaskID.Valid {
		if hasRec {
			_ = h.linkRecoveryMonitoringTask(ctx, issue.ID, recRow.ID, settled.TaskID)
		}
		return
	}

	skipReason := settled.SkipReason.String
	if skipReason == "superseded" || skipReason == "assignee_changed" {
		if hasRec {
			_ = h.supersedeRecoveryMonitor(ctx, recRow, det, skipReason, "")
		}
		return
	}
	var recID pgtype.UUID
	if hasRec {
		recID = recRow.ID
	}
	_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:               issue.ID,
		WorkspaceID:           issue.WorkspaceID,
		ExistingRecoveryID:    recID,
		Reason:                admissionRefusalReason(skipReason),
		PreferredOwner:        &recoveryTarget{Type: intent.TargetType, ID: uuidToString(intent.TargetID)},
		HeadVector:            headVector,
		EligibilityDeadlineAt: deliveryDeadline,
	})
}

func (h *Handler) findRecoveryRowForIntent(ctx context.Context, intent db.IssueHandoffDispatch) (db.IssueStepWatchdogAction, bool) {
	row, err := h.Queries.GetStepWatchdogRecoveryByIntentID(ctx, db.GetStepWatchdogRecoveryByIntentIDParams{
		IssueID:  intent.IssueID,
		IntentID: util.UUIDToString(intent.ID),
	})
	if err != nil {
		return db.IssueStepWatchdogAction{}, false
	}
	return row, true
}

func (h *Handler) recoveryTargetUsable(ctx context.Context, workspaceID pgtype.UUID, targetType string, targetID pgtype.UUID) bool {
	if !targetID.Valid {
		return false
	}
	switch targetType {
	case "agent":
		agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: targetID, WorkspaceID: workspaceID})
		if err != nil || agent.ArchivedAt.Valid || agent.SchedulingPausedAt.Valid {
			return false
		}
		return service.BackgroundAgentReachable(ctx, h.Queries, bgagents.Routing, workspaceID, util.UUIDToString(targetID))
	case "squad":
		squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: targetID, WorkspaceID: workspaceID})
		if err != nil || !squad.LeaderID.Valid {
			return false
		}
		leader, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: squad.LeaderID, WorkspaceID: workspaceID})
		if err != nil || leader.ArchivedAt.Valid || leader.SchedulingPausedAt.Valid {
			return false
		}
		return service.BackgroundAgentReachable(ctx, h.Queries, bgagents.Routing, workspaceID, util.UUIDToString(squad.LeaderID))
	}
	return false
}

func (h *Handler) evaluateRecoveryPRProof(ctx context.Context, issue db.Issue, recRow db.IssueStepWatchdogAction, hasRec bool, det *recoveryLedgerDetails, now time.Time) recoveryPRProofStatus {
	return h.evaluateRecoveryPRProofDetailed(ctx, issue, recRow, hasRec, det, now, "", true).Status
}

// recoveryProofUsable is the freshness contract of one PR snapshot: nonempty
// matching head, a non-null fetch time at least as new as the PR update, at most
// recoveryMaxProofAge old, and a nonempty rollup.
func recoveryProofUsable(pr db.ListEdgePullRequestsRow, now time.Time) bool {
	head := strings.TrimSpace(pr.PrHeadSha)
	snapHead := strings.TrimSpace(pr.HeadSha)
	return head != "" && snapHead != "" && head == snapHead &&
		pr.SnapshotFetchedAt.Valid &&
		(!pr.PrUpdatedAt.Valid || !pr.SnapshotFetchedAt.Time.Before(pr.PrUpdatedAt.Time)) &&
		now.Sub(pr.SnapshotFetchedAt.Time) <= recoveryMaxProofAge &&
		strings.TrimSpace(pr.ChecksRollupState) != ""
}

// classifyRecoveryPRRows applies the frozen freshness contract to the open and
// draft PRs of an issue. A snapshot is usable only with a nonempty matching
// head, a non-null fetch time at least as new as the PR update and at most
// recoveryMaxProofAge old. Fresh FAILURE/ERROR wins and names every red PR/head;
// otherwise a usable PENDING snapshot is a wait; otherwise any unusable snapshot
// is unknown, never green.
func classifyRecoveryPRRows(rows []db.ListEdgePullRequestsRow, now time.Time) (status recoveryPRProofStatus, red []recoveryHeadEntry, unknown []db.ListEdgePullRequestsRow) {
	hasPending := false
	for _, pr := range rows {
		if pr.Provider != "github" {
			unknown = append(unknown, pr)
			continue
		}
		usable := recoveryProofUsable(pr, now)
		rollup := strings.ToUpper(strings.TrimSpace(pr.ChecksRollupState))
		head := strings.TrimSpace(pr.PrHeadSha)
		if !usable {
			unknown = append(unknown, pr)
			continue
		}
		switch rollup {
		case "FAILURE", "ERROR":
			red = append(red, recoveryHeadEntry{PRID: util.UUIDToString(pr.PrID), HeadSHA: head})
		case "PENDING", "EXPECTED":
			hasPending = true
		case "SUCCESS":
			// Known success: the only state that counts as non-red proof.
		default:
			// An unrecognized rollup is unknown, never green.
			unknown = append(unknown, pr)
		}
	}
	slices.SortFunc(red, func(a, b recoveryHeadEntry) int {
		if a.PRID != b.PRID {
			return strings.Compare(a.PRID, b.PRID)
		}
		return strings.Compare(a.HeadSHA, b.HeadSHA)
	})
	switch {
	case len(red) > 0:
		return recoveryProofRed, red, unknown
	case hasPending:
		return recoveryProofPending, nil, unknown
	case len(unknown) > 0:
		return recoveryProofUnavailable, nil, unknown
	default:
		return recoveryProofOK, nil, nil
	}
}

func openRecoveryPRs(prs []db.ListEdgePullRequestsRow) []db.ListEdgePullRequestsRow {
	open := make([]db.ListEdgePullRequestsRow, 0, len(prs))
	for _, pr := range prs {
		if pr.State == "open" || pr.State == "draft" {
			open = append(open, pr)
		}
	}
	return open
}

// recoveryProofResult is one classification of the linked PRs. Fingerprint
// binds the result to the exact PR states, heads and rollups it read, so a
// prepared plan can be rejected when they change before it is committed.
type recoveryProofResult struct {
	Status      recoveryPRProofStatus
	Red         []recoveryHeadEntry
	Fingerprint string
	// Refreshed reports that the one bounded refresh for this proof already ran.
	Refreshed bool
}

// recoveryProofFingerprint is a stable digest input of the open PR facts a
// recovery classification depends on: PR, state, head, snapshot head, rollup and
// whether the snapshot is usable at now.
func recoveryProofFingerprint(prs []db.ListEdgePullRequestsRow, now time.Time) string {
	parts := make([]string, 0, len(prs))
	for _, pr := range openRecoveryPRs(prs) {
		parts = append(parts, strings.Join([]string{
			util.UUIDToString(pr.PrID), pr.State, strings.TrimSpace(pr.PrHeadSha),
			strings.TrimSpace(pr.HeadSha), strings.ToUpper(strings.TrimSpace(pr.ChecksRollupState)),
			// Freshness is part of the proof: a PR update newer than the snapshot,
			// or a snapshot that aged out, invalidates a prepared plan.
			strconv.FormatBool(recoveryProofUsable(pr, now)),
		}, "|"))
	}
	slices.Sort(parts)
	return strings.Join(parts, ";")
}

// currentRecoveryProofFingerprint reads the fingerprint with q, so a caller
// holding the workflow locks compares the live facts with its prepared plan.
func currentRecoveryProofFingerprint(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (string, error) {
	prs, err := q.ListEdgePullRequests(ctx, []pgtype.UUID{issueID})
	if err != nil {
		return "", err
	}
	return recoveryProofFingerprint(prs, time.Now()), nil
}

// evaluateRecoveryPRProofDetailed classifies the linked PRs and, when the proof
// is unknown, makes at most one bounded refresh through the existing GitHub
// fetch path before concluding. A non-empty gateKey shares that one refresh
// between concurrent ticks for the same occurrence and head vector.
func (h *Handler) evaluateRecoveryPRProofDetailed(ctx context.Context, issue db.Issue, recRow db.IssueStepWatchdogAction, hasRec bool, det *recoveryLedgerDetails, now time.Time, gateKey string, allowRefresh bool) recoveryProofResult {
	prs, err := h.Queries.ListEdgePullRequests(ctx, []pgtype.UUID{issue.ID})
	if err != nil {
		return recoveryProofResult{Status: recoveryProofUnavailable}
	}
	openPRs := openRecoveryPRs(prs)
	if len(openPRs) == 0 {
		return recoveryProofResult{Status: recoveryProofOK, Fingerprint: recoveryProofFingerprint(prs, now)}
	}
	status, red, unknown := classifyRecoveryPRRows(openPRs, now)
	result := recoveryProofResult{Status: status, Red: red, Fingerprint: recoveryProofFingerprint(prs, now), Refreshed: det.ProofRefreshed}
	if status != recoveryProofUnavailable || !allowRefresh {
		return result
	}
	refresh := func() {
		refreshCtx, cancel := context.WithTimeout(ctx, recoveryRefreshTimeout)
		defer cancel()
		for _, pr := range unknown {
			if pr.Provider != "github" {
				continue
			}
			if h.recoveryPRRefreshHook != nil {
				_ = h.recoveryPRRefreshHook(refreshCtx, pr)
			} else if h.PRRefresh != nil {
				h.PRRefresh.RefreshPullRequestSync(refreshCtx, pr.InstallationID, pr.RepoOwner, pr.RepoName, pr.PrNumber)
			}
		}
	}
	switch {
	case gateKey != "":
		recoveryRefreshes.do(gateKey, now, func() { h.refreshAcrossServers(ctx, issue, gateKey, refresh) })
		result.Refreshed = true
	case !det.ProofRefreshed:
		det.ProofRefreshed = true
		if hasRec {
			_ = h.persistRecoveryDetails(ctx, recRow.ID, issue.ID, *det)
		}
		refresh()
		result.Refreshed = true
	default:
		return result
	}
	if refreshed, rerr := h.Queries.ListEdgePullRequests(ctx, []pgtype.UUID{issue.ID}); rerr == nil {
		result.Status, result.Red, _ = classifyRecoveryPRRows(openRecoveryPRs(refreshed), now)
		result.Fingerprint = recoveryProofFingerprint(refreshed, now)
	}
	return result
}

type monitoredRecoveryCandidate struct {
	row      db.IssueStepWatchdogAction
	det      recoveryLedgerDetails
	deadline time.Time
}

func (h *Handler) sweepRecoveryMonitors(ctx context.Context, now time.Time) {
	var (
		afterCreated pgtype.Timestamptz
		afterID      pgtype.UUID
		candidates   []monitoredRecoveryCandidate
	)
	const maxPages = 1000
	for page := 0; page < maxPages && ctx.Err() == nil; page++ {
		batch, err := h.Queries.ListMonitoredStepWatchdogRecoveries(ctx, db.ListMonitoredStepWatchdogRecoveriesParams{
			AfterCreatedAt: afterCreated,
			AfterID:        afterID,
			BatchSize:      handoffSweepBatch,
		})
		if err != nil {
			slog.Warn("recovery monitor sweep: list failed", "error", err)
			return
		}
		if len(batch) == 0 {
			break
		}
		for _, row := range batch {
			var det recoveryLedgerDetails
			if len(row.Details) > 0 {
				_ = json.Unmarshal(row.Details, &det)
			}
			candidates = append(candidates, monitoredRecoveryCandidate{
				row:      row,
				det:      det,
				deadline: recoveryCandidateDeadline(row, det),
			})
		}
		last := batch[len(batch)-1]
		afterCreated = last.CreatedAt
		afterID = last.ID
		if len(batch) < handoffSweepBatch {
			break
		}
	}

	// Process earliest deadlines first so active monitoring rows never starve due holds.
	slices.SortFunc(candidates, func(a, b monitoredRecoveryCandidate) int {
		if !a.deadline.Equal(b.deadline) {
			if a.deadline.Before(b.deadline) {
				return -1
			}
			return 1
		}
		return a.row.CreatedAt.Time.Compare(b.row.CreatedAt.Time)
	})
	for _, c := range candidates {
		if ctx.Err() != nil {
			return
		}
		h.processMonitoredRecovery(ctx, c.row, c.det, now)
	}
}

func recoveryCandidateDeadline(row db.IssueStepWatchdogAction, det recoveryLedgerDetails) time.Time {
	best := row.CreatedAt.Time.Add(recoveryTransportDeadline)
	for _, raw := range []string{det.TerminalHoldDueAt, det.DeliveryDeadlineAt, det.EligibilityDeadlineAt} {
		if raw == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil && parsed.Before(best) {
			best = parsed
		}
	}
	if det.TaskCompletedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, det.TaskCompletedAt); err == nil {
			if d := parsed.Add(recoveryTransportDeadline); d.Before(best) {
				best = d
			}
		}
	}
	if det.FirstObservedMissingAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, det.FirstObservedMissingAt); err == nil {
			if d := parsed.Add(recoveryTransportDeadline); d.Before(best) {
				best = d
			}
		}
	}
	return best
}

func (h *Handler) processMonitoredRecovery(ctx context.Context, row db.IssueStepWatchdogAction, det recoveryLedgerDetails, now time.Time) {
	if row.Outcome == recoveryOutcomeClaimed {
		if det.IntentID != "" {
			intentID, err := parseUUIDLoose(det.IntentID)
			if err != nil || !intentID.Valid {
				h.settleMissingProofMonitor(ctx, row, det, now)
				return
			}
			intent, err := h.Queries.GetHandoffDispatch(ctx, intentID)
			if errors.Is(err, pgx.ErrNoRows) {
				h.settleMissingProofMonitor(ctx, row, det, now)
				return
			}
			if err != nil {
				return
			}
			switch intent.State {
			case handoffPending:
				if !now.Before(recoveryCandidateDeadline(row, det)) {
					h.processRecoveryPendingIntent(ctx, intent, now)
				}
				return
			case handoffDispatched:
				taskID := intent.TaskID
				if !taskID.Valid {
					taskID, _ = h.Queries.GetTaskByHandoffDispatch(ctx, intent.ID)
				}
				if !taskID.Valid {
					h.settleMissingProofMonitor(ctx, row, det, now)
					return
				}
				if err := h.linkRecoveryMonitoringTask(ctx, row.IssueID, row.ID, taskID); err != nil {
					return
				}
				det.State = recoveryOutcomeMonitoringTask
				det.TaskID = util.UUIDToString(taskID)
				row.Outcome = recoveryOutcomeMonitoringTask
			default: // skipped or failed
				skipReason := intent.SkipReason.String
				if skipReason == "superseded" || skipReason == "assignee_changed" || skipReason == "stopped" || skipReason == "project_stopped" || skipReason == "mode_off" {
					_ = h.supersedeRecoveryMonitor(ctx, row, det, skipReason, "")
					return
				}
				if skipReason == "protected_continuation" {
					det.ActiveContinuationObserved = true
					h.monitorPostWaitOrTask(ctx, row, det, pgtype.UUID{}, time.Time{}, now)
					return
				}
				_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
					IssueID:            row.IssueID,
					WorkspaceID:        row.WorkspaceID,
					ExistingRecoveryID: row.ID,
					Reason:             admissionRefusalReason(skipReason),
					PreferredOwner:     det.Owner,
					HeadVector:         det.HeadVector,
				})
				return
			}
		} else {
			if !det.ActiveContinuationObserved {
				h.settleMissingProofMonitor(ctx, row, det, now)
				return
			}
			h.monitorPostWaitOrTask(ctx, row, det, pgtype.UUID{}, time.Time{}, now)
			return
		}
	}

	// Outcome == monitoring_task
	taskID, err := parseUUIDLoose(det.TaskID)
	if err != nil || !taskID.Valid {
		if intentID, ierr := parseUUIDLoose(det.IntentID); ierr == nil && intentID.Valid {
			if tid, terr := h.Queries.GetTaskByHandoffDispatch(ctx, intentID); terr == nil && tid.Valid {
				taskID = tid
				det.TaskID = util.UUIDToString(tid)
				_ = h.linkRecoveryMonitoringTask(ctx, row.IssueID, row.ID, tid)
			}
		}
	}
	if !taskID.Valid {
		h.settleMissingProofMonitor(ctx, row, det, now)
		return
	}

	task, err := h.Queries.GetAgentTask(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		h.settleMissingProofMonitor(ctx, row, det, now)
		return
	}
	if err != nil {
		return
	}
	if isRecoveryActiveTaskStatus(task.Status) {
		_, _, _, _ = h.checkRecoveryMonitorSupersession(ctx, row, det)
		return
	}
	switch task.Status {
	case "completed", "failed", "cancelled":
		if !task.CompletedAt.Valid {
			h.settleMissingProofMonitor(ctx, row, det, now)
			return
		}
	default:
		h.settleMissingProofMonitor(ctx, row, det, now)
		return
	}

	det.TaskTerminalStatus = task.Status
	det.TaskCompletedAt = task.CompletedAt.Time.UTC().Format(time.RFC3339Nano)
	h.monitorPostWaitOrTask(ctx, row, det, task.ID, task.CompletedAt.Time, now)
}

func (h *Handler) checkRecoveryMonitorSupersession(ctx context.Context, row db.IssueStepWatchdogAction, det recoveryLedgerDetails) (db.Issue, stepWatchdogPolicy, bool, error) {
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		WorkspaceID: row.WorkspaceID,
		ID:          row.IssueID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = h.supersedeRecoveryMonitor(ctx, row, det, "issue_not_found", "")
		return db.Issue{}, stepWatchdogPolicy{}, true, nil
	}
	if err != nil {
		return db.Issue{}, stepWatchdogPolicy{}, false, err
	}
	cat := issuestatus.Category(ctx, h.Queries, issue.WorkspaceID, issue.Status)
	if cat == issuestatus.CategoryDone || cat == issuestatus.CategoryClosed {
		_ = h.supersedeRecoveryMonitor(ctx, row, det, "issue_terminal", "")
		return issue, stepWatchdogPolicy{}, true, nil
	}
	occ, err := resolveRecoveryOccurrence(ctx, h.Queries, issue)
	if err != nil {
		return issue, stepWatchdogPolicy{}, false, err
	}
	if occ.Key != row.OccurrenceKey {
		_ = h.supersedeRecoveryMonitor(ctx, row, det, "superseded_ordinary_status_change", util.UUIDToString(occ.ActivityID))
		return issue, stepWatchdogPolicy{}, true, nil
	}
	ws, err := h.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return issue, stepWatchdogPolicy{}, false, err
	}
	policy := stepWatchdogPolicyFromSettings(ws.Settings)
	if !policy.CanMutate() {
		_ = h.supersedeRecoveryMonitor(ctx, row, det, "mode_off", "")
		return issue, policy, true, nil
	}
	return issue, policy, false, nil
}

func (h *Handler) monitorPostWaitOrTask(ctx context.Context, row db.IssueStepWatchdogAction, det recoveryLedgerDetails, taskID pgtype.UUID, taskCompletedAt time.Time, now time.Time) {
	issue, policy, superseded, err := h.checkRecoveryMonitorSupersession(ctx, row, det)
	if err != nil || superseded {
		return
	}
	inScope, err := stepWatchdogAgentStepScope(ctx, h.Queries, issue)
	if err != nil || !inScope {
		return
	}

	var (
		recAgentID pgtype.UUID
		recStarted pgtype.Timestamptz
		recEnded   pgtype.Timestamptz
	)
	if taskID.Valid {
		if task, terr := h.Queries.GetAgentTask(ctx, taskID); terr == nil {
			recAgentID = task.AgentID
			recStarted = task.StartedAt
			recEnded = task.CompletedAt
		}
	}
	afterTS := row.CreatedAt.Time
	cont, err := h.Queries.GetRecoveryContinuationState(ctx, db.GetRecoveryContinuationStateParams{
		StopPrefix:              cheeseStopPrefix + "%",
		AfterTs:                 pgtype.Timestamptz{Time: afterTS, Valid: true},
		RecoveryAgentID:         recAgentID,
		RecoveryTaskStartedAt:   recStarted,
		RecoveryTaskCompletedAt: recEnded,
		IssueID:                 issue.ID,
		RecoveryTaskID:          taskID,
	})
	if err != nil {
		return
	}
	if cont.ProjectStopped || cont.SelfOrParentStopped {
		return
	}
	if cont.HasActiveTask || cont.HasLiveWakeup || cont.HasHumanWait || cont.HasOpenChild || cont.HasPendingPr || cont.HasOpenDecision {
		if !det.ActiveContinuationObserved || det.QuiescenceAnchorAt != "" {
			det.ActiveContinuationObserved = true
			det.QuiescenceAnchorAt = ""
			_ = h.persistRecoveryDetails(ctx, row.ID, row.IssueID, det)
		}
		return
	}

	var anchor time.Time
	if det.QuiescenceAnchorAt != "" {
		if parsed, perr := time.Parse(time.RFC3339Nano, det.QuiescenceAnchorAt); perr == nil {
			anchor = parsed
		}
	}
	if anchor.IsZero() {
		switch {
		case cont.LatestNonRecoveryTaskEndedAt.Valid:
			anchor = cont.LatestNonRecoveryTaskEndedAt.Time
		case det.ActiveContinuationObserved:
			anchor = now
		case !taskCompletedAt.IsZero():
			anchor = taskCompletedAt
		default:
			anchor = now
		}
		det.QuiescenceAnchorAt = anchor.UTC().Format(time.RFC3339Nano)
	}

	dueBase := anchor
	if cont.LastOrdinaryProgressAt.Valid {
		progDue := cont.LastOrdinaryProgressAt.Time.Add(policy.Threshold())
		if progDue.After(dueBase) {
			dueBase = progDue
		}
		det.OrdinaryProgressAnchor = cont.LastOrdinaryProgressAt.Time.UTC().Format(time.RFC3339Nano)
	}
	holdDue := dueBase.Add(recoveryTransportDeadline)
	det.TerminalHoldDueAt = holdDue.UTC().Format(time.RFC3339Nano)

	if now.Before(dueBase) {
		_ = h.persistRecoveryDetails(ctx, row.ID, row.IssueID, det)
		return
	}

	_ = h.persistRecoveryDetails(ctx, row.ID, row.IssueID, det)
	_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:            issue.ID,
		WorkspaceID:        issue.WorkspaceID,
		ExistingRecoveryID: row.ID,
		RecoveryTaskID:     taskID,
		Reason:             recoveryReasonNoContinuation,
		PreferredOwner:     det.Owner,
		HeadVector:         det.HeadVector,
		TaskTerminalStatus: det.TaskTerminalStatus,
		TaskCompletedAt:    taskCompletedAt,
		QuiescenceAnchorAt: anchor,
		TerminalHoldDueAt:  holdDue,
	})
}

func (h *Handler) settleMissingProofMonitor(ctx context.Context, row db.IssueStepWatchdogAction, det recoveryLedgerDetails, now time.Time) {
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		WorkspaceID: row.WorkspaceID,
		ID:          row.IssueID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = h.supersedeRecoveryMonitor(ctx, row, det, "issue_not_found", "")
		return
	}
	if err != nil {
		return
	}
	cat := issuestatus.Category(ctx, h.Queries, issue.WorkspaceID, issue.Status)
	if cat == issuestatus.CategoryDone || cat == issuestatus.CategoryClosed {
		_ = h.supersedeRecoveryMonitor(ctx, row, det, "issue_terminal", "")
		return
	}
	ws, err := h.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return
	}
	if !stepWatchdogPolicyFromSettings(ws.Settings).CanMutate() {
		_ = h.supersedeRecoveryMonitor(ctx, row, det, "mode_off", "")
		return
	}

	firstObs := now
	if det.FirstObservedMissingAt != "" {
		if parsed, perr := time.Parse(time.RFC3339Nano, det.FirstObservedMissingAt); perr == nil {
			firstObs = parsed
		}
	} else {
		det.FirstObservedMissingAt = firstObs.UTC().Format(time.RFC3339Nano)
	}
	holdDue := firstObs.Add(recoveryTransportDeadline)
	if det.TerminalHoldDueAt == "" {
		det.TerminalHoldDueAt = holdDue.UTC().Format(time.RFC3339Nano)
	}
	_ = h.persistRecoveryDetails(ctx, row.ID, row.IssueID, det)

	_, _ = h.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:                issue.ID,
		WorkspaceID:            issue.WorkspaceID,
		ExistingRecoveryID:     row.ID,
		Reason:                 recoveryReasonProofUnavailable,
		PreferredOwner:         det.Owner,
		HeadVector:             det.HeadVector,
		FirstObservedMissingAt: firstObs,
		TerminalHoldDueAt:      holdDue,
	})
}

func (h *Handler) supersedeRecoveryMonitor(ctx context.Context, row db.IssueStepWatchdogAction, det recoveryLedgerDetails, reason, activityID string) error {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := h.Queries.WithTx(tx)
	lockedRow, err := q.LockStepWatchdogRecoveryByID(ctx, db.LockStepWatchdogRecoveryByIDParams{
		ID:      row.ID,
		IssueID: row.IssueID,
	})
	if err != nil {
		return err
	}
	if lockedRow.Outcome == recoveryOutcomeHeld || lockedRow.Outcome == recoveryOutcomeSuperseded {
		return nil
	}
	if len(lockedRow.Details) > 0 {
		_ = json.Unmarshal(lockedRow.Details, &det)
	}
	det.State = recoveryOutcomeSuperseded
	det.Reason = reason
	if activityID != "" && det.SupersedingActivityID == "" {
		det.SupersedingActivityID = activityID
	}
	det.SettledAt = time.Now().UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(det)
	if err != nil {
		return err
	}
	if _, err := q.UpdateStepWatchdogRecovery(ctx, db.UpdateStepWatchdogRecoveryParams{
		ID:      lockedRow.ID,
		Outcome: recoveryOutcomeSuperseded,
		Details: raw,
	}); err != nil {
		return err
	}
	if reason == "superseded_ordinary_status_change" || reason == "issue_terminal" {
		if prior, exists, rerr := readIdleGuardReceipt(ctx, q, row.WorkspaceID, row.IssueID); rerr == nil && exists && prior.State == idleGuardResumed {
			_ = deleteIdleGuardReceipt(ctx, q, row.WorkspaceID, row.IssueID)
		}
	}
	return tx.Commit(ctx)
}

func (h *Handler) persistRecoveryDetails(ctx context.Context, recoveryID, issueID pgtype.UUID, det recoveryLedgerDetails) error {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := h.Queries.WithTx(tx)
	lockedRow, err := q.LockStepWatchdogRecoveryByID(ctx, db.LockStepWatchdogRecoveryByIDParams{
		ID:      recoveryID,
		IssueID: issueID,
	})
	if err != nil {
		return err
	}
	if lockedRow.Outcome == recoveryOutcomeHeld || lockedRow.Outcome == recoveryOutcomeSuperseded {
		return nil
	}
	var cur recoveryLedgerDetails
	if len(lockedRow.Details) > 0 {
		_ = json.Unmarshal(lockedRow.Details, &cur)
	}
	if det.ProofRefreshed {
		cur.ProofRefreshed = true
	}
	if det.TaskTerminalStatus != "" {
		cur.TaskTerminalStatus = det.TaskTerminalStatus
	}
	if det.TaskCompletedAt != "" {
		cur.TaskCompletedAt = det.TaskCompletedAt
	}
	if det.FirstObservedMissingAt != "" && cur.FirstObservedMissingAt == "" {
		cur.FirstObservedMissingAt = det.FirstObservedMissingAt
	}
	if det.QuiescenceAnchorAt != "" && cur.QuiescenceAnchorAt == "" {
		cur.QuiescenceAnchorAt = det.QuiescenceAnchorAt
	} else if det.ActiveContinuationObserved && det.QuiescenceAnchorAt == "" {
		cur.QuiescenceAnchorAt = ""
	}
	cur.ActiveContinuationObserved = det.ActiveContinuationObserved
	if det.OrdinaryProgressAnchor != "" {
		cur.OrdinaryProgressAnchor = det.OrdinaryProgressAnchor
	}
	if det.TerminalHoldDueAt != "" {
		cur.TerminalHoldDueAt = det.TerminalHoldDueAt
	}
	if det.Reason != "" && cur.Reason == "" {
		cur.Reason = det.Reason
	}
	raw, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	if _, err := q.UpdateStepWatchdogRecovery(ctx, db.UpdateStepWatchdogRecoveryParams{
		ID:      lockedRow.ID,
		Outcome: lockedRow.Outcome,
		Details: raw,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
