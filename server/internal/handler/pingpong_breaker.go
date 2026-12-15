package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	stalledLabelName        = "stalled"
	stalledLabelDescription = "Stopped by a guard: needs a person or a new plan, not another run."
	stalledLabelColor       = "#d97706"
	stalledReasonKey        = "stalled_reason"
)

// onPingPongTripped runs after the ping-pong breaker refused a run (CHE-12599).
// It stamps the issue: label stalled and metadata stalled_reason. Both writes
// are idempotent, so a refusal that repeats changes nothing.
func (h *Handler) onPingPongTripped(ctx context.Context, e service.PingPongTripped) {
	issue, err := h.Queries.GetIssue(ctx, e.IssueID)
	if err != nil {
		slog.Warn("ping-pong breaker: load issue failed", "err", err, "issue_id", uuidToString(e.IssueID))
		return
	}
	reason := fmt.Sprintf("pingpong: blocked %d times in 24 h without progress", e.Cycles)
	if err := h.stampStalled(ctx, issue, reason); err != nil {
		slog.Warn("ping-pong breaker: stamp failed", "err", err, "issue_id", uuidToString(e.IssueID))
	}
}

// stampStalled adds the stalled label and records why. The saved view on that
// label is the Stalled queue.
func (h *Handler) stampStalled(ctx context.Context, issue db.Issue, reason string) error {
	label, err := h.Queries.EnsureIssueLabelByName(ctx, db.EnsureIssueLabelByNameParams{
		WorkspaceID: issue.WorkspaceID, Name: stalledLabelName, Description: stalledLabelDescription, Color: stalledLabelColor,
	})
	if err != nil {
		return err
	}
	if _, err := h.Queries.AttachLabelToIssue(ctx, db.AttachLabelToIssueParams{IssueID: issue.ID, LabelID: label.ID, WorkspaceID: issue.WorkspaceID}); err != nil {
		return err
	}
	// ErrNoRows: the same reason is already set.
	if _, err := setIssueMetadataValue(ctx, h.Queries, issue.WorkspaceID, issue.ID, stalledReasonKey, reason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}
