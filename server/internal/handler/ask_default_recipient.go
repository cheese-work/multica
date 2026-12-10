package handler

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// defaultAskRecipient is the one member an ask goes to when it names nobody: the
// member the issue was requested for, else the workspace's longest-standing
// owner. The result is the same on every call, so a retry reaches the same person.
// It is invalid only when the workspace has no owner.
func defaultAskRecipient(ctx context.Context, queries *db.Queries, issue db.Issue) (pgtype.UUID, error) {
	for _, candidate := range []pgtype.UUID{issue.RequestedByID, issue.RequesterUserID} {
		if !candidate.Valid {
			continue
		}
		_, err := queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: candidate, WorkspaceID: issue.WorkspaceID})
		if err == nil {
			return candidate, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, err
		}
	}
	owner, err := queries.GetWorkspaceOwnerUserID(ctx, issue.WorkspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, nil
	}
	return owner, err
}
