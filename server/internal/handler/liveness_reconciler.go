package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// The liveness reconciler is a level-triggered sweep: every tick it looks at
// the issues an agent owns and re-runs the ones nothing will continue, instead
// of waiting for an edge (a status move, a comment, a wakeup) that may never
// come. Workspace setting liveness_reconciler.mode picks shadow (log only) or
// active (enqueue one continuation run through the normal enqueue gates).
const (
	livenessSweepInterval = 5 * time.Minute
	livenessSweepTimeout  = 2 * time.Minute
	// livenessMaxRefusals is how many reconciles in a row may fail to start a
	// run (a run limit, a workflow refusal) before the issue is held with the
	// refusal as the reason.
	livenessMaxRefusals = 3
	// livenessMaxActions bounds the runs and holds one workspace pass starts.
	livenessMaxActions = 25
	// livenessMaxReconciles is how many runs in a row the reconciler starts for
	// an issue whose status does not change; the next orphaning holds it.
	livenessMaxReconciles = 3
	// livenessAttemptsReset forgets old reconciles of an issue: a stall a day
	// later is a new stall.
	livenessAttemptsReset = 24 * time.Hour

	livenessMoveSource = "liveness_reconciler"
)

// livenessStatuses are the statuses whose handler is an agent.
var livenessStatuses = []string{"todo", issuestatus.InProgress, "agent_review"}

// The typed blocked_reason of a held issue.
const (
	livenessBlockedReason        = "liveness-reconcile-no-progress"
	livenessBlockedReasonRefused = "liveness-reconcile-refused"
)

// livenessPageLimit and livenessMaxPages bound the orphans one workspace pass
// reads. They are variables so a test can shrink them. A pass that stops
// before the end of the list leaves its cursor in livenessCursors, and the next
// pass resumes after it, so no orphan is starved behind persistent earlier ones.
var (
	livenessPageLimit int32    = 100
	livenessMaxPages           = 50
	livenessCursors   sync.Map // workspace id string -> db.ListLivenessOrphansRow
)

// RunLivenessReconciler sweeps until ctx ends.
func (h *Handler) RunLivenessReconciler(ctx context.Context) {
	ticker := time.NewTicker(livenessSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tickCtx, cancel := context.WithTimeout(ctx, livenessSweepTimeout)
			h.SweepLiveness(tickCtx)
			cancel()
		}
	}
}

// SweepLiveness runs one pass over every workspace whose reconciler is not off.
func (h *Handler) SweepLiveness(ctx context.Context) {
	workspaces, err := h.Queries.ListLivenessReconcilerWorkspaces(ctx)
	if err != nil {
		slog.Warn("liveness reconciler: list workspaces failed", "error", err)
		return
	}
	for _, ws := range workspaces {
		if ctx.Err() != nil {
			return
		}
		policy := livenessPolicyFromSettings(ws.Settings)
		if policy.Mode == livenessOff {
			continue
		}
		if err := h.reconcileWorkspaceLiveness(ctx, ws.ID, policy); err != nil {
			slog.Warn("liveness reconciler: workspace pass failed", "workspace_id", util.UUIDToString(ws.ID), "error", err)
		}
	}
}

func (h *Handler) reconcileWorkspaceLiveness(ctx context.Context, workspaceID pgtype.UUID, policy livenessPolicy) error {
	key := util.UUIDToString(workspaceID)
	var cursor *db.ListLivenessOrphansRow
	if saved, ok := livenessCursors.Load(key); ok {
		if row, ok := saved.(db.ListLivenessOrphansRow); ok {
			cursor = &row
		}
	}
	actions := 0
	for page := 0; page < livenessMaxPages && actions < livenessMaxActions; page++ {
		params := livenessOrphanParams(workspaceID, policy)
		params.PageLimit = livenessPageLimit
		if cursor != nil {
			params.AfterID, params.AfterSince = cursor.ID, cursor.OrphanedSince
		}
		orphans, err := h.Queries.ListLivenessOrphans(ctx, params)
		if err != nil {
			return fmt.Errorf("list orphans: %w", err)
		}
		for i := range orphans {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if actions >= livenessMaxActions {
				livenessCursors.Store(key, *cursor)
				return nil
			}
			cursor = &orphans[i]
			if h.visitLivenessOrphan(ctx, workspaceID, orphans[i], policy) {
				actions++
			}
		}
		if int32(len(orphans)) < livenessPageLimit {
			livenessCursors.Delete(key) // reached the end: the next pass starts over
			return nil
		}
	}
	if cursor != nil {
		livenessCursors.Store(key, *cursor)
	}
	return nil
}

func livenessOrphanParams(workspaceID pgtype.UUID, policy livenessPolicy) db.ListLivenessOrphansParams {
	return db.ListLivenessOrphansParams{
		WorkspaceID: workspaceID, Statuses: livenessStatuses, StopPrefix: cheeseStopPrefix + "%",
		OrphanSeconds: policy.OrphanAfter().Seconds(),
	}
}

// visitLivenessOrphan logs the orphan in shadow mode, or reconciles it in
// active mode. It reports whether it started a run or a hold.
func (h *Handler) visitLivenessOrphan(ctx context.Context, workspaceID pgtype.UUID, orphan db.ListLivenessOrphansRow, policy livenessPolicy) bool {
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: workspaceID, ID: orphan.ID})
	if err != nil {
		slog.Warn("liveness reconciler: load issue failed", "issue_id", util.UUIDToString(orphan.ID), "error", err)
		return false
	}
	// A person is the wait (a member-filtered wakeup, a mention of a member in
	// the newest comment, a person-handled step): not a stall.
	wait, err := h.idleGuardHumanWait(ctx, issue)
	if err != nil {
		slog.Warn("liveness reconciler: human wait check failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
		return false
	}
	if wait != "" {
		return false
	}
	if policy.Mode != livenessActive {
		slog.Info("liveness reconciler candidate",
			"mode", policy.Mode, "issue_id", util.UUIDToString(issue.ID), "owner", util.UUIDToString(issue.AssigneeID),
			"status", issue.Status, "reason", "no run, wakeup or decision wait", "orphaned_since", orphan.OrphanedSince.Time.UTC().Format(time.RFC3339))
		return false
	}
	acted, err := h.reconcileOrphan(ctx, issue.WorkspaceID, issue.ID, policy)
	if err != nil {
		slog.Warn("liveness reconciler: reconcile failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
	}
	return acted
}

// reconcileOrphan resumes one orphan, or holds it when earlier reconciles
// brought no progress. The issue row is locked in the order every issue writer
// takes, the orphan test runs again under that lock, and the claim, the
// status-step re-entry and the run commit in one transaction. A run, wakeup,
// decision, pause or stop that appeared since the scan therefore wins, and a
// refused run leaves no claim behind.
func (h *Handler) reconcileOrphan(ctx context.Context, workspaceID, issueID pgtype.UUID, policy livenessPolicy) (bool, error) {
	lk, err := h.lockDeferredSwitchIssue(ctx, issueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lk.close(ctx)
	qtx, issue := lk.qtx, lk.issue

	params := livenessOrphanParams(workspaceID, policy)
	params.IssueID, params.PageLimit = issue.ID, 1
	still, err := qtx.ListLivenessOrphans(ctx, params)
	if err != nil || len(still) == 0 {
		return false, err
	}
	claim, err := qtx.ClaimLivenessReconcile(ctx, db.ClaimLivenessReconcileParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, Status: issue.Status,
		ResetSeconds: livenessAttemptsReset.Seconds(), CooldownSeconds: policy.OrphanAfter().Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // another tick reconciled it a moment ago
	}
	if err != nil {
		return false, fmt.Errorf("claim: %w", err)
	}
	switch {
	case int(claim.Refusals) >= livenessMaxRefusals:
		return true, h.holdLivenessIssue(ctx, lk, livenessBlockedReasonRefused,
			fmt.Sprintf("%d reconciles in a row could not start a run; the last refusal was: %s.", claim.Refusals, claim.LastRefusal))
	case int(claim.Attempts) > livenessMaxReconciles:
		return true, h.holdLivenessIssue(ctx, lk, livenessBlockedReason,
			fmt.Sprintf("%d continuation runs did not move it.", int(claim.Attempts)-1))
	}
	resumeErr := h.resumeLivenessIssue(ctx, lk, int(claim.Attempts))
	if resumeErr == nil {
		return true, nil
	}
	// The run was not started, so the claim rolls back with the transaction. Count
	// the refusal on its own so a persistent one ends in a hold, not a retry on
	// every sweep.
	lk.close(ctx)
	reason := resumeErr.Error()
	if len(reason) > 300 {
		reason = reason[:300]
	}
	if _, err := h.Queries.RecordLivenessRefusal(ctx, db.RecordLivenessRefusalParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, Status: issue.Status, Reason: pgtype.Text{String: reason, Valid: true},
		ResetSeconds: livenessAttemptsReset.Seconds(),
	}); err != nil {
		return false, fmt.Errorf("record refusal: %w (cause: %w)", err, resumeErr)
	}
	return false, resumeErr
}

// resumeLivenessIssue starts the run of the step's resolved handler. A step
// with a handler is re-entered, so the handoff rules (sticky assignee,
// reviewer routing, run limits) pick the owner and the run in one write; an
// issue with no handler step keeps its assignee and gets its run directly.
func (h *Handler) resumeLivenessIssue(ctx context.Context, lk *lockedDeferredSwitchIssue, attempts int) error {
	qtx, issue := lk.qtx, lk.issue
	def, _, err := issueworkflow.ForIssue(ctx, qtx, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil {
		return err
	}
	var (
		taskID      pgtype.UUID
		afterCommit func(context.Context)
	)
	if step, ok := livenessHandlerStep(def, issue.Status); ok && step {
		extra := map[string]any{"attempt": attempts}
		move, err := h.moveIssueOnEdgeTxAs(ctx, qtx, issue, issue.Status, livenessMoveSource, extra, true, nil, workflowCaller{enterCurrent: true})
		if err != nil {
			var notConfirmed *service.StopNotConfirmedError
			if errors.As(err, &notConfirmed) {
				_ = lk.tx.Rollback(ctx)
				h.recordStopNotConfirmed(ctx, issue, "system", "", notConfirmed)
			}
			return err
		}
		if move.RunRefused != nil {
			return fmt.Errorf("run not started: %w", move.RunRefused)
		}
		taskID, afterCommit = move.TaskID, func(ctx context.Context) { move.AfterCommit(ctx) }
	} else {
		id, after, err := h.TaskService.EnqueueIssueRunInTx(ctx, qtx, issue, pgtype.UUID{}, pgtype.UUID{}, nil)
		if err != nil {
			return fmt.Errorf("run not started: %w", err)
		}
		taskID, afterCommit = id, func(context.Context) { after() }
	}
	if !taskID.Valid {
		return errors.New("run not started: no task was created")
	}
	if err := qtx.SetLivenessReconcileTask(ctx, db.SetLivenessReconcileTaskParams{IssueID: issue.ID, TaskID: taskID}); err != nil {
		return fmt.Errorf("link task: %w", err)
	}
	if err := lk.tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	lk.release()
	afterCommit(ctx)
	slog.Info("liveness reconciler enqueued", "issue_id", util.UUIDToString(issue.ID), "status", issue.Status, "attempt", attempts, "task_id", util.UUIDToString(taskID))
	return nil
}

// livenessHandlerStep reports whether def has a step for status that hands the
// issue to a handler.
func livenessHandlerStep(def *issueworkflow.Definition, status string) (handsOff, ok bool) {
	if def == nil {
		return false, false
	}
	step, found := def.Step(status)
	if !found {
		return false, false
	}
	return step.HandsOff(), true
}

// holdLivenessIssue moves an issue the reconciler could not revive to blocked,
// with a system comment and a typed blocked_reason, so the stall is visible. A
// workflow with no way to blocked keeps the issue on its step and still records
// the comment and the reason once.
func (h *Handler) holdLivenessIssue(ctx context.Context, lk *lockedDeferredSwitchIssue, reason, detail string) error {
	qtx, issue := lk.qtx, lk.issue
	canBlock, err := statusAvailableToIssue(ctx, qtx, issue, issuestatus.Blocked)
	if err != nil {
		return err
	}
	var move *edgeMove
	if canBlock {
		m, err := h.moveIssueOnEdgeTx(ctx, qtx, issue, issuestatus.Blocked, livenessMoveSource, map[string]any{"kind": reason, "detail": detail}, true, nil)
		switch {
		case err == nil:
			move = &m
			issue = m.Issue
		case isWorkflowRefusal(err):
			slog.Warn("liveness reconciler: workflow refuses blocking, recording the reason only", "err", err, "issue_id", util.UUIDToString(issue.ID))
		default:
			var notConfirmed *service.StopNotConfirmedError
			if errors.As(err, &notConfirmed) {
				_ = lk.tx.Rollback(ctx)
				h.recordStopNotConfirmed(ctx, issue, "system", "", notConfirmed)
			}
			return err
		}
	}
	if move == nil && recordedBlockedReason(issue.Metadata) == reason {
		return nil
	}
	outcome := "Holding it in blocked so a person or the blocked handler decides next."
	if move == nil {
		outcome = "Its workflow has no way to blocked, so it stays on its step."
	}
	created, err := qtx.CreateComment(ctx, db.CreateCommentParams{
		ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Type: "system",
		Content: fmt.Sprintf("Liveness reconciler (`%s`): this issue had no run, wakeup or decision wait in %s. %s %s",
			reason, lk.issue.Status, detail, outcome),
	})
	if err != nil {
		return err
	}
	if _, err := setIssueMetadataValue(ctx, qtx, issue.WorkspaceID, issue.ID, "blocked_reason", reason); err != nil {
		return err
	}
	if err := lk.tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit hold: %w", err)
	}
	lk.release()
	if move != nil {
		move.AfterCommit(ctx)
	}
	slog.Info("liveness reconciler held", "issue_id", util.UUIDToString(issue.ID), "from", lk.issue.Status, "reason", reason)
	h.publishIdleGuardComment(ctx, issue.WorkspaceID, issue.ID, created.Comment())
	return nil
}
