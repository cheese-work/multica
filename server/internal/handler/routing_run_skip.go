package handler

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// redundantRoutingRunReason returns a bounded reason only for a configured
// background routing step whose state already has a durable handler.
// Merged auto-close is owned by closeOrDispatch and tryAutoCloseMergedIssue so
// block mode takes its done edge and warn mode still dispatches its handler.
func (h *Handler) redundantRoutingRunReason(ctx context.Context, q *db.Queries, issue db.Issue) (string, error) {
	if issue.AssigneeType.Valid && issue.AssigneeType.String != "agent" {
		return "", nil
	}
	isRoutingTask, err := service.IsRoutingTask(ctx, q, issue, issue.AssigneeID)
	if err != nil {
		return "", err
	}
	if !isRoutingTask {
		return "", nil
	}
	switch issue.Status {
	case "need_decision":
		open, err := q.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{
			WorkspaceID: issue.WorkspaceID,
			IssueID:     issue.ID,
		})
		if err != nil {
			return "", err
		}
		if open {
			return "open_decision", nil
		}
	case "blocked":
		if blocked, err := q.HasOpenIssueBlockers(ctx, db.HasOpenIssueBlockersParams{
			WorkspaceID: issue.WorkspaceID,
			IssueID:     issue.ID,
		}); err != nil {
			return "", err
		} else if blocked {
			return "active_blocker", nil
		}
		if h.blockedRunSkipModeFor(ctx, q, issue, issue.AssigneeID) != "off" {
			if _, linked, err := h.onQueries(q).blockedEntryLink(ctx, issue, issue.AssigneeID); err != nil {
				return "", err
			} else if linked {
				return "active_wakeup", nil
			}
		}
	}
	return "", nil
}

// skipRedundantRoutingDispatch checks redundantRoutingRunReason on the status
// dispatch path, records blocked_entry_link when skipping an active wakeup, and
// settles any pending handoff intent.
func (h *Handler) skipRedundantRoutingDispatch(ctx context.Context, issue db.Issue, agentID pgtype.UUID, intentID pgtype.UUID) string {
	reason, err := h.redundantRoutingRunReason(ctx, h.Queries, issue)
	if err != nil {
		slog.Warn("routing run skip check failed; starting run", "issue_id", uuidToString(issue.ID), "error", err)
		return ""
	}
	if reason == "" {
		return ""
	}
	if reason == "active_wakeup" {
		_, details, linked, err := h.linkBlockedEntryInTx(ctx, h.Queries, issue, agentID)
		if err != nil || !linked {
			if err != nil {
				slog.Warn("routing run skip: link not recorded; starting run", "err", err, "issue_id", uuidToString(issue.ID))
			}
			return ""
		}
		h.recordReviewActivity(ctx, issue.ID, "system", "", activityBlockedEntryLinked, details)
	}
	slog.Info("background routing run skipped", "issue_id", uuidToString(issue.ID), "reason", reason)
	h.skipHandoffIntent(ctx, intentID, reason)
	return reason
}

// skipRedundantRoutingEdgeInTx checks redundantRoutingRunReason inside an edge
// transaction after auto-close, recording blocked_entry_link in q when skipping
// an active wakeup.
func (h *Handler) skipRedundantRoutingEdgeInTx(ctx context.Context, q *db.Queries, issue db.Issue) (string, map[string]string, error) {
	reason, err := h.redundantRoutingRunReason(ctx, q, issue)
	if err != nil || reason == "" {
		return "", nil, err
	}
	if reason == "active_wakeup" {
		_, details, linked, err := h.linkBlockedEntryInTx(ctx, q, issue, issue.AssigneeID)
		if err != nil || !linked {
			return "", nil, err
		}
		return reason, details, nil
	}
	return reason, nil, nil
}
