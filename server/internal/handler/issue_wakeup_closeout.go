package handler

import (
	"context"
	"log/slog"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// advanceSourceTaskWakeupStep carries non-observer wakeups registered by run
// forward when that same run parks the issue in blocked. A post-merge closeout
// run often arms its condition/time wakeup while the issue is still at merged
// and then transitions merged -> blocked in the same turn; keeping the wakeup
// stamped with merged would cause the wakeup run to wake up step-moved against
// its own park (CHE-11316). External or coordinator moves to blocked have nil
// or a different run ID, so they still trigger workflow_step_moved.
func (h *Handler) advanceSourceTaskWakeupStep(ctx context.Context, run *db.AgentTaskQueue, prev, issue db.Issue) {
	if h.DB == nil || run == nil || !run.ID.Valid || prev.Status == issue.Status || issue.Status != issuestatus.Blocked {
		return
	}
	if _, err := h.DB.Exec(ctx, `
		UPDATE issue_wakeup
		SET workflow_step = $3, updated_at = clock_timestamp()
		WHERE issue_id = $1
		  AND source_task_id = $2
		  AND workflow_step = $4
		  AND COALESCE(purpose, '') != 'observe'
	`, issue.ID, run.ID, issue.Status, prev.Status); err != nil {
		slog.Warn("workflow: advance wakeup step into blocked failed",
			"issue_id", uuidToString(issue.ID), "task_id", uuidToString(run.ID), "error", err)
	}
}
