package handler

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// noteEdgeBlock writes one system comment and the blocked_reason metadata for a
// move to blocked that a workflow edge made on its own. The move happens once
// per decision (a concurrent writer that wins leaves no move), so the comment
// is as rare as the block. Every other target is left alone.
func (h *Handler) noteEdgeBlock(ctx context.Context, before db.Issue, d issueworkflow.Decision) {
	if d.To != issuestatus.Blocked || before.Status == issuestatus.Blocked {
		return
	}
	notice := issueworkflow.EdgeBlockNotice(d, before.Status)
	created, err := h.Queries.CreateComment(ctx, db.CreateCommentParams{
		ID: dbid.NewV7(), IssueID: before.ID, WorkspaceID: before.WorkspaceID,
		AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Content: notice, Type: "system",
	})
	if err != nil {
		slog.Warn("workflow edge: block notice failed", "err", err, "issue_id", uuidToString(before.ID))
		return
	}
	if _, err := setIssueMetadataValue(ctx, h.Queries, before.WorkspaceID, before.ID, "blocked_reason", "workflow_edge: "+d.Reason); err != nil {
		slog.Warn("workflow edge: set blocked_reason failed", "err", err, "issue_id", uuidToString(before.ID))
	}
	comment := created.Comment()
	h.publish(protocol.EventCommentCreated, uuidToString(before.WorkspaceID), "system", "", map[string]any{
		"comment":             commentToResponse(comment, nil, nil),
		"issue_title":         before.Title,
		"issue_assignee_type": textToPtr(before.AssigneeType),
		"issue_assignee_id":   uuidToPtr(before.AssigneeID),
		"issue_status":        issuestatus.Blocked,
		"issue_revision":      created.IssueRevision,
	})
}
