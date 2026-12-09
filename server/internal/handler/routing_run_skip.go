package handler

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// redundantRoutingRunReason returns a bounded reason only for a configured
// background routing step whose state already has a durable handler.
func (h *Handler) redundantRoutingRunReason(ctx context.Context, q *db.Queries, issue db.Issue) (string, error) {
	isRoutingTask, err := service.IsRoutingTask(ctx, q, issue, issue.AssigneeID)
	if err != nil {
		return "", err
	}
	if !isRoutingTask {
		return "", nil
	}
	switch issue.Status {
	case "need_decision":
		open, err := q.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
		if err != nil {
			return "", err
		}
		if open {
			return "open_decision", nil
		}
	case "blocked":
		if blocked, err := h.issueHasOpenBlockers(ctx, issue.WorkspaceID, issue.ID); err != nil {
			return "", err
		} else if blocked {
			return "active_blocker", nil
		}
		wakeups, err := q.ListIssueWakeups(ctx, db.ListIssueWakeupsParams{AgentIds: []pgtype.UUID{issue.AssigneeID}, WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
		if err != nil {
			return "", err
		}
		blockedOn := metadataString(issue.Metadata, blockedOnMetadataKey)
		for _, wakeup := range wakeups {
			candidate := db.IssueWakeup{
				ID: wakeup.ID, WorkspaceID: wakeup.WorkspaceID, IssueID: wakeup.IssueID,
				AgentID: wakeup.AgentID, Enabled: wakeup.Enabled, DisabledAt: wakeup.DisabledAt,
				ExpiresAt: wakeup.ExpiresAt, MaxFires: wakeup.MaxFires, FireCount: wakeup.FireCount,
				OnTimeout: wakeup.OnTimeout, LastError: wakeup.LastError, Condition: wakeup.Condition,
			}
			if wakeup.Enabled && !wakeup.DisabledAt.Valid && (!wakeup.ExpiresAt.Valid || wakeup.ExpiresAt.Time.After(time.Now())) &&
				(!wakeup.MaxFires.Valid || wakeup.FireCount < wakeup.MaxFires.Int32) && wakeup.OnTimeout.String == "wake" &&
				wakeup.LastError.String == "" && blockedOnMatches(blockedOn, candidate) && service.WakeupRunAdmitted(ctx, q, issue.ID, issue.AssigneeID) {
				return "active_wakeup", nil
			}
		}
	case "merged":
		if h.autoCloseMode(ctx, issue.WorkspaceID) == "off" || h.workspaceAutomationMode(ctx, issue.WorkspaceID, settingMergedAutoClose) == "off" {
			return "", nil
		}
		def, err := h.issueWorkflowDef(ctx, issue)
		if err != nil {
			return "", err
		}
		if def == nil || !def.Has("done") {
			return "", nil
		}
		mergedStep, ok := def.Step("merged")
		if !ok || !slices.ContainsFunc(mergedStep.Edges, func(e issueworkflow.Edge) bool { return e.To == "done" }) {
			return "", nil
		}
		if closed, err := h.canAutoCloseMergedIssue(ctx, h.DB, q, issue); err != nil {
			return "", err
		} else if closed {
			return "auto_close_ready", nil
		}
	}
	return "", nil
}
