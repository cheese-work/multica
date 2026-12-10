package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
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
	livenessPageLimit     = 100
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

// livenessBlockedReason is the typed reason on a held issue.
const livenessBlockedReason = "liveness-reconcile-no-progress"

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
	orphans, err := h.Queries.ListLivenessOrphans(ctx, db.ListLivenessOrphansParams{
		WorkspaceID: workspaceID, Statuses: livenessStatuses, StopPrefix: cheeseStopPrefix + "%",
		OrphanSeconds: policy.OrphanAfter().Seconds(), PageLimit: livenessPageLimit,
	})
	if err != nil {
		return fmt.Errorf("list orphans: %w", err)
	}
	for _, orphan := range orphans {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: workspaceID, ID: orphan.ID})
		if err != nil {
			slog.Warn("liveness reconciler: load issue failed", "issue_id", util.UUIDToString(orphan.ID), "error", err)
			continue
		}
		// A person is the wait (a member-filtered wakeup, a mention of a member
		// in the newest comment, a person-handled step): not a stall.
		wait, err := h.idleGuardHumanWait(ctx, issue)
		if err != nil || wait != "" {
			if err != nil {
				slog.Warn("liveness reconciler: human wait check failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
			}
			continue
		}
		if policy.Mode != livenessActive {
			slog.Info("liveness reconciler candidate",
				"mode", policy.Mode, "issue_id", util.UUIDToString(issue.ID), "owner", util.UUIDToString(issue.AssigneeID),
				"status", issue.Status, "reason", "no run, wakeup or decision wait", "orphaned_since", orphan.OrphanedSince.Time.UTC().Format(time.RFC3339))
			continue
		}
		h.reconcileOrphan(ctx, issue, policy)
	}
	return nil
}

// reconcileOrphan enqueues one continuation run for the issue's assignee, or
// holds the issue when earlier reconciles brought no progress.
func (h *Handler) reconcileOrphan(ctx context.Context, issue db.Issue, policy livenessPolicy) {
	attempts, err := h.Queries.ClaimLivenessReconcile(ctx, db.ClaimLivenessReconcileParams{
		IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, Status: issue.Status,
		ResetSeconds: livenessAttemptsReset.Seconds(), CooldownSeconds: policy.OrphanAfter().Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return // another tick reconciled it a moment ago
	}
	if err != nil {
		slog.Warn("liveness reconciler: claim failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
		return
	}
	if attempts > livenessMaxReconciles {
		h.holdLivenessIssue(ctx, issue, int(attempts)-1)
		return
	}
	task, err := h.TaskService.EnqueueTaskForIssue(ctx, issue)
	if err != nil {
		// Run budget, loop breaker, paused agent and the like refuse here; the
		// claim counts, so a permanent refusal ends in a hold, not a retry loop.
		slog.Info("liveness reconciler: enqueue refused", "issue_id", util.UUIDToString(issue.ID), "attempt", attempts, "error", err)
		return
	}
	if err := h.Queries.SetLivenessReconcileTask(ctx, db.SetLivenessReconcileTaskParams{IssueID: issue.ID, TaskID: task.ID}); err != nil {
		slog.Warn("liveness reconciler: task link failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
	}
	slog.Info("liveness reconciler enqueued", "issue_id", util.UUIDToString(issue.ID), "owner", util.UUIDToString(issue.AssigneeID),
		"status", issue.Status, "attempt", attempts, "task_id", util.UUIDToString(task.ID))
}

// holdLivenessIssue moves an issue the reconciler could not revive to blocked,
// with a system comment and a typed blocked_reason, so the stall is visible.
func (h *Handler) holdLivenessIssue(ctx context.Context, issue db.Issue, reconciles int) {
	available, err := statusAvailableToIssue(ctx, h.Queries, issue, issuestatus.Blocked)
	if err != nil || !available {
		slog.Warn("liveness reconciler: no blocked status to hold in", "issue_id", util.UUIDToString(issue.ID), "error", err)
		return
	}
	var comment db.Comment
	guard := func(ctx context.Context, q *db.Queries, params *db.UpdateIssueParams) error {
		locked, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return err
		}
		if locked.Revision != params.ExpectedRevision.Int64 {
			return fmt.Errorf("liveness reconciler: issue changed since it was read: %w", pgx.ErrNoRows)
		}
		created, err := q.CreateComment(ctx, db.CreateCommentParams{
			ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true},
			Content: fmt.Sprintf("Liveness reconciler: this issue had no run, wakeup or decision wait in %s, and %d continuation runs did not move it. Holding it in blocked so a person or the blocked handler decides next.",
				issue.Status, reconciles),
			Type: "system",
		})
		if err != nil {
			return err
		}
		comment = created.Comment()
		if _, err := setIssueMetadataValue(ctx, q, issue.WorkspaceID, issue.ID, "blocked_reason", livenessBlockedReason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		current, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return err
		}
		params.ExpectedRevision = pgtype.Int8{Int64: current.Revision, Valid: true}
		return nil
	}
	extra := map[string]any{"kind": "no_progress", "reconciles": reconciles}
	moved, _, err := h.tryMoveIssueOnEdge(withIssueMoveGuard(ctx, guard), issue, issuestatus.Blocked, livenessMoveSource, extra, true)
	switch {
	case err != nil && isStaleMove(err):
		return
	case err != nil:
		slog.Warn("liveness reconciler: hold failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
		return
	case !moved:
		return
	}
	slog.Info("liveness reconciler held", "issue_id", util.UUIDToString(issue.ID), "from", issue.Status, "reconciles", reconciles)
	h.publishIdleGuardComment(ctx, issue.WorkspaceID, issue.ID, comment)
}
