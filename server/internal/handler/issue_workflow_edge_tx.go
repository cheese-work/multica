package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// edgeMove is what moveIssueOnEdgeTx leaves for the caller.
type edgeMove struct {
	Issue db.Issue
	// StatusActivityID is the history row the move wrote; invalid when none.
	StatusActivityID pgtype.UUID
	// RunRefused is why the next step's run was not inserted (budget, triage,
	// a pending run already holds the slot). The move is written regardless; a
	// caller that needs both or neither rolls back on it.
	RunRefused error
	// TaskID is the run that carries the move: the one the move inserted, or the
	// pending run that held the slot (a duplicate). Invalid when no run was
	// started or found (CHE-2860).
	TaskID pgtype.UUID
	// IntentID is the durable handoff dispatch intent created in this move's
	// transaction, when armed by recovery.
	IntentID pgtype.UUID
	// AfterCommit publishes the move and runs the work that follows a commit;
	// it reports whether a run for the next step's handler now exists. Call it
	// only after the caller's transaction committed.
	AfterCommit func(ctx context.Context) (ranHandler bool)
}

// moveIssueOnEdgeTx writes the status change a workflow edge stands for, its
// history row, the run budget's step grant and the next step's run with q, the
// queries of the caller's transaction. Nothing is visible until the caller
// commits, and a later failure in the caller's transaction takes all of it
// back. The caller holds no issue locks yet: this takes the status-archive
// guard, the project lock and the issue row in the order every issue write
// uses. issue is the row the caller decided on; a concurrent writer that
// changed it first (revision) wins and the error is pgx.ErrNoRows.
//
// A handoff check that cannot run inside the transaction refuses the move: a
// run whose stop is not confirmed returns *service.StopNotConfirmedError with
// nothing written. The move reads through q wherever it can, so the caller's
// connection is the one it waits on. overlay is the next run's Composio
// overlay, built before the transaction opened (prepareEdgeRunOverlay).
func (h *Handler) moveIssueOnEdgeTx(ctx context.Context, q *db.Queries, issue db.Issue, to, source string, extra map[string]any, startHandler bool, overlay *service.PreparedRuntimeMCPOverlay) (edgeMove, error) {
	return h.moveIssueOnEdgeTxAs(ctx, q, issue, to, source, extra, startHandler, overlay, workflowCaller{})
}

type edgeRecoveryHook struct {
	intentSeed    *handoffIntentSeed
	forceAssignee *issueworkflow.StepAssignee
	afterWrite    func(ctx context.Context, q *db.Queries, updated db.Issue, activity *db.ActivityLog, intentID pgtype.UUID) error
}

// moveIssueOnEdgeTxAs is moveIssueOnEdgeTx for a move that carries a caller's
// handoff options (the deferred switch re-enters the current step).
func (h *Handler) moveIssueOnEdgeTxAs(ctx context.Context, q *db.Queries, issue db.Issue, to, source string, extra map[string]any, startHandler bool, overlay *service.PreparedRuntimeMCPOverlay, caller workflowCaller) (edgeMove, error) {
	return h.moveIssueOnEdgeTxWithRecovery(ctx, q, issue, to, source, extra, startHandler, overlay, caller, nil)
}

func (h *Handler) moveIssueOnEdgeTxWithRecovery(ctx context.Context, q *db.Queries, issue db.Issue, to, source string, extra map[string]any, startHandler bool, overlay *service.PreparedRuntimeMCPOverlay, caller workflowCaller, recovery *edgeRecoveryHook) (edgeMove, error) {
	th := h.onQueries(q)
	params := db.UpdateIssueParams{
		ID:               issue.ID,
		ExpectedRevision: pgtype.Int8{Int64: issue.Revision, Valid: true},
		Status:           pgtype.Text{String: to, Valid: true},
		AssigneeType:     issue.AssigneeType,
		AssigneeID:       issue.AssigneeID,
		StartDate:        issue.StartDate,
		DueDate:          issue.DueDate,
		ParentIssueID:    issue.ParentIssueID,
		ProjectID:        issue.ProjectID,
		Stage:            issue.Stage,
	}
	if err := assertIssueStatusStillActive(ctx, q, issue.WorkspaceID, to); err != nil {
		return edgeMove{}, err
	}
	// Every system path into a step with an outcome_measured block gate meets
	// it here (CHE-12607): the done edge of pr.merged, agent_done, CI and merge
	// automation alike.
	if err := h.guardOutcomeMove(ctx, q, issue, to); err != nil {
		return edgeMove{}, err
	}
	// A PR-fact edge into a red_proof step meets that gate too (CHE-12995).
	if err := h.guardRedProofMove(ctx, q, issue, to, source); err != nil {
		return edgeMove{}, err
	}
	assigneeTouched := false
	if recovery != nil && recovery.forceAssignee != nil {
		if params.AssigneeType.String != recovery.forceAssignee.Type || params.AssigneeID != recovery.forceAssignee.ID {
			params.AssigneeType = pgtype.Text{String: recovery.forceAssignee.Type, Valid: true}
			params.AssigneeID = recovery.forceAssignee.ID
			assigneeTouched = true
		}
	}
	handoff, write, err := h.decideIssueWorkflowWith(ctx, q, issue, &params, true, assigneeTouched, false, caller)
	if err != nil {
		return edgeMove{}, fmt.Errorf("workflow refused the move: %w", err)
	}
	write.system = true
	rec := &statusRecord{workspaceID: issue.WorkspaceID, trigger: statusTriggerFromSystem(edgeMoveCause(source))}
	if recovery != nil && recovery.intentSeed != nil {
		rec.intent = recovery.intentSeed
	}
	// The block an exhausted budget causes names its refusal, so a later refusal
	// can find the status and target the block hid.
	if id, ok := extra["refusal_id"].(string); ok && source == "run_budget" {
		rec.trigger.Cause.Ref = map[string]string{"refusal_id": id}
	}
	// An approved action's restore names the action that paid for it.
	if id, ok := extra["action_id"].(string); ok && source == "run_budget" {
		rec.trigger.Cause.Ref = map[string]string{"action_id": id}
	}
	// A merge names the PRs that moved the issue, in the timeline and in the row.
	if source == "pr_automation" {
		if prs, ok := extra["pull_requests"].(string); ok {
			rec.trigger.Cause.Ref = map[string]string{"pr": prs}
		}
		rec.trigger.Cause.PRs, _ = extra["pr_refs"].([]service.StatusPRRef)
	}
	if handoff != nil {
		rec.handoffWorkflow = handoff.def.Name
	}
	// params carries every field from the revision-checked snapshot. Upstream's
	// writeIssueLocked takes untouched nullable fields from the locked row (nil
	// rawFields), which is the same row here; a handoff's assignee is kept.
	updated, _, cancelledWakeups, err := h.writeIssueLocked(withStatusRecord(ctx, rec), q, issue.WorkspaceID, params, write, nil, handoff != nil)
	if err != nil {
		return edgeMove{}, fmt.Errorf("status write failed: %w", err)
	}

	assigneeChanged := handoff != nil &&
		(issue.AssigneeType.String != updated.AssigneeType.String || uuidToString(issue.AssigneeID) != uuidToString(updated.AssigneeID))
	var willRun bool
	var trigger service.IssueRunTrigger
	if handoff != nil && startHandler && (recovery == nil || recovery.intentSeed == nil) {
		trigger, willRun = th.IssueService.WillEnqueueRun(ctx, service.IssueTriggerInput{
			Issue: updated, PrevStatus: issue.Status, AssigneeChanged: true, StatusChanged: true, EnteredHandoffStep: true,
		}, service.IssueTriggerProbe{})
		willRun = willRun && !handoff.suppressRun
	}
	// One close check before the run is enqueued (CHE-7671): a clean issue that
	// enters an auto-close step takes its done edge in this transaction, and one
	// that waits for its merge starts no run.
	var (
		closed               *edgeMove
		closedDetails        string
		pendingMerge         bool
		pendingOutcome       bool
		pendingDetails       string
		routingSkipReason    string
		linkedBlockedDetails map[string]string
	)
	if willRun && entersAutoCloseStep(updated.Status) {
		switch d := th.closeOrDispatch(ctx, updated); d.Outcome {
		case closeOutcomeClosed:
			inner, err := h.moveIssueOnEdgeTx(ctx, q, updated, "done", "auto_close", map[string]any{"predicates": d.Predicates}, false, nil)
			if err != nil {
				slog.Warn("auto close: move failed; the step's run starts", "err", err, "issue_id", uuidToString(updated.ID))
				break
			}
			closed, closedDetails, willRun = &inner, d.Predicates, false
		case closeOutcomePendingMerge:
			pendingMerge, pendingDetails, willRun = true, d.Predicates, false
		case closeOutcomePendingOutcome:
			pendingOutcome, pendingDetails, willRun = true, d.Predicates, false
		}
	}
	if willRun {
		var skipErr error
		routingSkipReason, linkedBlockedDetails, skipErr = h.skipRedundantRoutingEdgeInTx(ctx, q, updated)
		if skipErr != nil {
			return edgeMove{}, fmt.Errorf("check redundant routing run: %w", skipErr)
		}
		if routingSkipReason != "" {
			willRun = false
			if linkedBlockedDetails != nil {
				if refreshed, err := q.GetIssue(ctx, updated.ID); err == nil {
					updated = refreshed
				}
			}
			slog.Info("background routing run skipped", "issue_id", uuidToString(updated.ID), "reason", routingSkipReason)
		}
	}
	var handoffDetails map[string]string
	if handoff != nil {
		reason := routingSkipReason
		if handoff.reviewHeadAnswered != nil {
			reason = "review_head_answered"
		}
		handoffDetails = workflowHandoffPayload(updated, handoff, th.workflowHandoffBrief(ctx, updated, handoff), willRun, reason)
	}
	// The block an exhausted budget causes is a consequence of exhaustion, and
	// it lands before the window's exhaustion claim: it must not grant. The
	// grant comes before the run is admitted, so the run reads the balance it
	// grants.
	if source != "run_budget" && source != edgeSourceIdleGuardRecovery && source != edgeSourceIdleGuardRecoveryHold {
		if err := service.GrantRunBudgetStep(ctx, q, updated, issue.Status, dispatch.BudgetRecoveryCaller(ctx)); err != nil {
			return edgeMove{}, fmt.Errorf("grant run budget step: %w", err)
		}
	}

	var (
		runAfter     func()
		runTaskID    pgtype.UUID
		runRefused   error
		cancelAfter  func()
		duplicateRun bool
	)
	// The previous owner's still-queued runs go with the reassignment, whether
	// or not the new owner gets a run (CHE-12369).
	if assigneeChanged {
		priorAfter, err := th.TaskService.CancelQueuedPriorAssigneeRunsInTx(ctx, q, updated, issue.AssigneeType.String, issue.AssigneeID)
		if err != nil {
			return edgeMove{}, err
		}
		cancelAfter = priorAfter
	}
	// A handler step whose agent is archived runs nothing: the caller that needs
	// the run (a budget resume) sees why and rolls the move back.
	if handoff != nil && startHandler && !willRun && updated.AssigneeType.String == "agent" {
		if agent, err := q.GetAgent(ctx, updated.AssigneeID); err == nil && agent.ArchivedAt.Valid {
			runRefused = service.ErrAgentArchived
		}
	}
	if willRun {
		var notConfirmed *service.StopNotConfirmedError
		if err := service.StopGate(ctx, q, updated.ID); errors.As(err, &notConfirmed) {
			return edgeMove{}, err
		}
		// An agent step run is inserted by EnqueueIssueRunInTx, which a stale run
		// would block; only a squad stage handoff keeps its earlier runs.
		if trigger.AssigneeType == "agent" || !trigger.WorkflowHandoff {
			staleAfter, err := th.TaskService.CancelStaleStepRunsInTx(ctx, q, updated, trigger.AgentID)
			if err != nil {
				return edgeMove{}, err
			}
			cancelAfter = chainAfterCommit(cancelAfter, staleAfter)
		}
		if trigger.AssigneeType == "agent" {
			runTaskID, runAfter, err = th.TaskService.EnqueueIssueRunInTx(ctx, q, updated, pgtype.UUID{}, pgtype.UUID{}, overlay)
		} else if trigger.WorkflowHandoff {
			runTaskID, runAfter, err = th.enqueueWorkflowSquadLeaderRunInTx(ctx, q, updated)
		} else {
			runTaskID, runAfter, err = th.enqueueSquadLeaderRunInTx(ctx, q, updated)
		}
		duplicateRun = errors.Is(err, service.ErrDuplicatePendingTask)
		switch {
		case err == nil:
		case duplicateRun, errors.Is(err, service.ErrRunBudgetExhausted), errors.Is(err, service.ErrStageQueueFull), errors.Is(err, service.ErrAdmissionDeferred), errors.Is(err, service.ErrReviewHeadAnswered), errors.Is(err, service.ErrIssueInTriage), errors.Is(err, service.ErrIntakeHold), errors.Is(err, service.ErrAgentPaused),
			errors.Is(err, service.ErrRecoveryCaused), errors.Is(err, errSquadLeaderNotAdmitted):
			runRefused = err
		default:
			return edgeMove{}, err
		}
	}

	if errors.Is(runRefused, service.ErrStageQueueFull) && handoffDetails != nil {
		handoffDetails["run"] = "false"
		handoffDetails["run_reason"] = handoffRunReasonStageQueueFull
		delete(handoffDetails, "note")
	}

	payload := map[string]any{
		"assignee_changed": assigneeChanged,
		"status_changed":   issue.Status != to,
		"prev_status":      issue.Status,
		"creator_type":     issue.CreatorType,
		"creator_id":       uuidToString(issue.CreatorID),
		"source":           source,
	}
	for k, v := range extra {
		if k != "pr_refs" {
			payload[k] = v
		}
	}
	if assigneeChanged {
		payload["prev_assignee_type"] = textToPtr(issue.AssigneeType)
		payload["prev_assignee_id"] = uuidToPtr(issue.AssigneeID)
	}
	if handoffDetails != nil {
		payload["workflow_handoff"] = handoffDetails
	}
	if rec.activity != nil {
		payload["activity_id"] = uuidToString(rec.activity.ID)
	}

	afterCommit := func(ctx context.Context) (ranHandler bool) {
		defer func() {
			switch {
			case closed != nil:
				closed.AfterCommit(ctx)
				h.recordReviewActivity(ctx, issue.ID, "system", "", activityAutoClosed, map[string]string{"predicates": closedDetails})
			case pendingMerge:
				h.recordReviewActivity(ctx, issue.ID, "system", "", activityAutoClosePending, map[string]string{"predicates": pendingDetails})
			case pendingOutcome:
				h.recordPendingOutcome(ctx, updated, pendingDetails)
			case linkedBlockedDetails != nil:
				h.recordReviewActivity(ctx, issue.ID, "system", "", activityBlockedEntryLinked, linkedBlockedDetails)
			}
		}()
		payload["issue"] = h.issueResponseWithCategory(ctx, updated)
		h.broadcastCancelledWakeups(ctx, issue.WorkspaceID, cancelledWakeups)
		h.finishRecordedHandoff(ctx, rec, handoffDetails)
		h.publish(protocol.EventIssueUpdated, uuidToString(updated.WorkspaceID), "system", "", payload)
		h.publishRecordedStatusActivity(rec, "system", "")
		if cancelAfter != nil {
			cancelAfter()
		}
		switch {
		case duplicateRun:
			// A sibling run holds the slot; it delivers the move only if it is
			// the queued assignment-level run for the step the issue is in now.
			ranHandler = h.queuedRunCarriesWrite(ctx, updated, trigger.AgentID)
		case runAfter != nil:
			runAfter()
			ranHandler = true
		}
		if updated.ParentIssueID.Valid || issue.ParentIssueID.Valid {
			h.processChildEvents(ctx, updated.ParentIssueID, issue.ParentIssueID)
		}
		return ranHandler
	}
	var activityID pgtype.UUID
	if rec.activity != nil {
		activityID = rec.activity.ID
	}
	if closed != nil {
		updated = closed.Issue
	}
	if recovery != nil && recovery.afterWrite != nil {
		if err := recovery.afterWrite(ctx, q, updated, rec.activity, rec.intentID); err != nil {
			return edgeMove{}, err
		}
	}
	return edgeMove{Issue: updated, StatusActivityID: activityID, RunRefused: runRefused, TaskID: runTaskID, IntentID: rec.intentID, AfterCommit: afterCommit}, nil
}

// prepareEdgeRunOverlay builds, outside any transaction, the Composio overlay
// of the run moving issue to `to` would insert: it decides the move's handoff
// the way moveIssueOnEdgeTx will and builds the overlay for that handler. Nil
// when no agent run follows. If the workflow changes before the move, the
// overlay no longer matches the run's agent and the run takes none.
func (h *Handler) prepareEdgeRunOverlay(ctx context.Context, issue db.Issue, to string, startHandler bool) *service.PreparedRuntimeMCPOverlay {
	if !startHandler {
		return nil
	}
	params := db.UpdateIssueParams{
		ID:           issue.ID,
		Status:       pgtype.Text{String: to, Valid: true},
		AssigneeType: issue.AssigneeType,
		AssigneeID:   issue.AssigneeID,
		ProjectID:    issue.ProjectID,
	}
	handoff, err := h.applyIssueWorkflow(ctx, h.Queries, issue, &params, true, false, false, workflowCaller{})
	if err != nil || handoff == nil || params.AssigneeType.String != "agent" {
		return nil
	}
	issue.Status, issue.AssigneeType, issue.AssigneeID = to, params.AssigneeType, params.AssigneeID
	return h.TaskService.PrepareIssueRunOverlay(ctx, issue, pgtype.UUID{})
}

// errSquadLeaderNotAdmitted is why a squad's leader got no run: the access gate
// refused it, or the squad is gone.
var errSquadLeaderNotAdmitted = errors.New("squad leader run not admitted")

// enqueueSquadLeaderRunInTx is the in-transaction form of
// enqueueSquadLeaderTaskOutcome for the platform as the actor: the leader's
// access gate and the run insert both read and write through q.
func (h *Handler) enqueueSquadLeaderRunInTx(ctx context.Context, q *db.Queries, issue db.Issue) (pgtype.UUID, func(), error) {
	return h.enqueueSquadLeaderRunAsInTx(ctx, q, issue, pgtype.UUID{}, "system", "")
}

// enqueueSquadLeaderRunAsInTx is enqueueSquadLeaderRunInTx for a caller: a
// member who moves the issue is the leader run's accountable human, so the gate
// judges that member, never the issue's creator (mirrors
// enqueueSquadLeaderTaskOutcome).
func (h *Handler) enqueueSquadLeaderRunAsInTx(ctx context.Context, q *db.Queries, issue db.Issue, triggerCommentID pgtype.UUID, actorType, actorID string) (pgtype.UUID, func(), error) {
	return h.enqueueSquadLeaderRunWithOverlayInTx(ctx, q, issue, triggerCommentID, actorType, actorID, nil)
}

// enqueueSquadLeaderRunWithOverlayInTx is enqueueSquadLeaderRunAsInTx for a run
// whose Composio overlay was built before the transaction opened.
func (h *Handler) enqueueSquadLeaderRunWithOverlayInTx(ctx context.Context, q *db.Queries, issue db.Issue, triggerCommentID pgtype.UUID, actorType, actorID string, overlay *service.PreparedRuntimeMCPOverlay) (pgtype.UUID, func(), error) {
	return h.enqueueSquadLeaderRunModeInTx(ctx, q, issue, triggerCommentID, actorType, actorID, overlay, false)
}

func (h *Handler) enqueueWorkflowSquadLeaderRunInTx(ctx context.Context, q *db.Queries, issue db.Issue) (pgtype.UUID, func(), error) {
	return h.enqueueWorkflowSquadLeaderRunAsInTx(ctx, q, issue, pgtype.UUID{}, "system", "")
}

func (h *Handler) enqueueWorkflowSquadLeaderRunAsInTx(ctx context.Context, q *db.Queries, issue db.Issue, triggerCommentID pgtype.UUID, actorType, actorID string) (pgtype.UUID, func(), error) {
	return h.enqueueWorkflowSquadLeaderRunWithOverlayInTx(ctx, q, issue, triggerCommentID, actorType, actorID, nil)
}

func (h *Handler) enqueueWorkflowSquadLeaderRunWithOverlayInTx(ctx context.Context, q *db.Queries, issue db.Issue, triggerCommentID pgtype.UUID, actorType, actorID string, overlay *service.PreparedRuntimeMCPOverlay) (pgtype.UUID, func(), error) {
	return h.enqueueSquadLeaderRunModeInTx(ctx, q, issue, triggerCommentID, actorType, actorID, overlay, true)
}

func (h *Handler) enqueueSquadLeaderRunModeInTx(ctx context.Context, q *db.Queries, issue db.Issue, triggerCommentID pgtype.UUID, actorType, actorID string, overlay *service.PreparedRuntimeMCPOverlay, workflowHandoff bool) (pgtype.UUID, func(), error) {
	squad, err := q.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return pgtype.UUID{}, nil, errSquadLeaderNotAdmitted
	}
	originator := actorID
	if actorType != "member" {
		if handoffOriginator, ok := h.TaskService.StatusHandoffOriginator(ctx, issue); ok {
			originator = uuidToString(handoffOriginator)
		} else {
			originator = uuidToString(h.TaskService.OriginatorForIssueTask(ctx, issue, triggerCommentID))
		}
	}
	if !h.canEnqueueSquadLeader(ctx, squad.LeaderID, actorType, actorID, originator, uuidToString(issue.WorkspaceID)) {
		return pgtype.UUID{}, nil, errSquadLeaderNotAdmitted
	}
	if workflowHandoff {
		return h.TaskService.EnqueueWorkflowSquadLeaderRunInTx(ctx, q, issue, squad.LeaderID, squad.ID, triggerCommentID, memberActorUserID(actorType, actorID), overlay)
	}
	return h.TaskService.EnqueueSquadLeaderRunInTx(ctx, q, issue, squad.LeaderID, squad.ID, triggerCommentID, memberActorUserID(actorType, actorID), overlay)
}

// onQueries is a handler whose reads go through q, the queries of a
// transaction the caller holds open: a read through the pool would wait for a
// second connection while this one is held, and enough such moves at once
// starve the pool. Only the fields the edge move reads are carried: copying
// all of *h would read FeatureFlags, which a test rewrites while a detached
// run-budget goroutine is still moving an edge.
func (h *Handler) onQueries(q *db.Queries) *Handler {
	th := &Handler{Queries: q, TaskService: h.TaskService.TxScoped(q)}
	if h.IssueService != nil {
		issues := *h.IssueService
		issues.Queries = q
		issues.TaskService = th.TaskService
		th.IssueService = &issues
	}
	return th
}
