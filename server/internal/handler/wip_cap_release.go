package handler

import (
	"context"
	"log/slog"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// RegisterWIPCapRelease wakes the runtimes of WIP-held runs whenever an issue
// leaves the started lifecycle category, which is when its owner's slot frees
// (CHE-12093, CHE-12943). Every status writer publishes
// issue:updated with prev_status after its commit, so one bus listener covers
// them all: the handlers, the Qoder lifecycle, the failed-run reset, the
// decision park and the PR-merge completion. A deleted issue frees its slot
// too. The wake is a latency hook: admission stays with the claim, so a missed
// wake only delays a held run until its runtime polls.
func (h *Handler) RegisterWIPCapRelease(bus *events.Bus) {
	bus.Subscribe(protocol.EventIssueUpdated, func(e events.Event) {
		payload, _ := e.Payload.(map[string]any)
		prev, _ := payload["prev_status"].(string)
		status, ok := issuePayloadStatus(payload["issue"])
		if prev == "" || !ok || status == prev {
			return
		}
		if h.leftStartedCategory(e.WorkspaceID, prev, status) {
			h.wakeWIPHeld(e.WorkspaceID)
		}
	})
	bus.Subscribe(protocol.EventIssueDeleted, func(e events.Event) {
		h.wakeWIPHeld(e.WorkspaceID)
	})
}

// leftStartedCategory reports a move out of the started lifecycle category. An
// unreadable catalog counts as no move: the wake is only a latency hook.
func (h *Handler) leftStartedCategory(workspaceID, prev, status string) bool {
	id, err := parseUUIDString(workspaceID)
	if err != nil || !id.Valid {
		return false
	}
	ctx := context.Background()
	if issuestatus.Category(ctx, h.Queries, id, prev) != issuestatus.CategoryStarted {
		return false
	}
	return issuestatus.Category(ctx, h.Queries, id, status) != issuestatus.CategoryStarted
}

// issuePayloadStatus reads the status from either issue payload shape.
func issuePayloadStatus(v any) (string, bool) {
	switch issue := v.(type) {
	case IssueResponse:
		return issue.Status, true
	case map[string]any:
		status, ok := issue["status"].(string)
		return status, ok
	}
	return "", false
}

// wakeWIPHeld wakes the held runs of a workspace. A failure is logged: the next
// claim still admits the run, so nothing waits on the wake.
func (h *Handler) wakeWIPHeld(workspaceID string) {
	id, err := parseUUIDString(workspaceID)
	if err != nil || !id.Valid {
		return
	}
	if _, err := h.TaskService.ReleaseWIPHeld(context.Background(), id); err != nil {
		slog.Warn("release wip held runs failed", "workspace_id", workspaceID, "error", err)
	}
}
