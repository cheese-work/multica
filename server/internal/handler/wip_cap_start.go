package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// wipFullCode is the machine code of a refused start (CHE-12943).
const wipFullCode = "wip_full"

// guardAgentWIPStart refuses an agent's write that moves an unstarted issue
// into a started category while the issue's owner is at its WIP cap. Members
// and system writers are never refused: their starts are stamped by the
// issue_wip_stamp trigger and counted. Writes between started statuses
// (reviews, merges, decision resumes, handoffs) and writes to an unstarted or
// terminal status are never gated. It runs in the write's transaction, after
// the issue row is locked, so the status it reads is the one the write replaces.
//
// The owner is the issue's assignee agent after the write. The starts of one
// owner are serialized by an advisory lock, not by the agent row: a status
// write already holds the issue row, and every other path takes the agent row
// before issue rows (MUL-9501), so locking the agent here could deadlock.
func guardAgentWIPStart(ctx context.Context, q *db.Queries, params db.UpdateIssueParams) error {
	actor, _ := ctx.Value(wakeupActorKey{}).(wakeupActor)
	if actor.kind != "agent" || !params.Status.Valid {
		return nil
	}
	issue, err := q.GetIssue(ctx, params.ID)
	if err != nil {
		return err
	}
	if issue.Status == params.Status.String || issue.WipStartedAt.Valid {
		return nil
	}
	if issuestatus.Category(ctx, q, issue.WorkspaceID, issue.Status) != issuestatus.CategoryUnstarted ||
		issuestatus.Category(ctx, q, issue.WorkspaceID, params.Status.String) != issuestatus.CategoryStarted {
		return nil
	}
	assigneeType, assigneeID := issue.AssigneeType, issue.AssigneeID
	if params.AssigneeType.Valid || params.AssigneeID.Valid {
		assigneeType, assigneeID = params.AssigneeType, params.AssigneeID
	}
	owner := service.WIPStartOwner(assigneeType, assigneeID)
	if !owner.Valid {
		return nil
	}
	if err := service.LockWIPOwner(ctx, q, owner); err != nil {
		return err
	}
	return service.AdmitWIPStart(ctx, q, issue, owner)
}

// writeWIPFullError answers a refused start with 409 wip_full.
func writeWIPFullError(w http.ResponseWriter, err error) bool {
	var full *service.ErrWIPFull
	if !errors.As(err, &full) {
		return false
	}
	writeErrorCode(w, http.StatusConflict, wipFullCode, full.Error())
	return true
}
