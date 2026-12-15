package handler

import (
	"context"
	"log/slog"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// RegisterWIPCapRelease wakes the runtimes of WIP-held todo runs whenever an
// issue leaves in_progress (CHE-12093). Every status writer publishes
// issue:updated with prev_status after its commit, so one bus listener covers
// them all: the handlers, the Qoder lifecycle, the failed-run reset, the
// decision park and the PR-merge completion. A deleted issue frees its slot
// too. The wake is a latency hook: admission stays with the claim, so a missed
// wake only delays a held run until its runtime polls.
func (h *Handler) RegisterWIPCapRelease(bus *events.Bus) {
	bus.Subscribe(protocol.EventIssueUpdated, func(e events.Event) {
		payload, _ := e.Payload.(map[string]any)
		if prev, _ := payload["prev_status"].(string); prev != "in_progress" {
			return
		}
		if status, ok := issuePayloadStatus(payload["issue"]); !ok || status == "in_progress" {
			return
		}
		h.wakeWIPHeld(e.WorkspaceID)
	})
	bus.Subscribe(protocol.EventIssueDeleted, func(e events.Event) {
		h.wakeWIPHeld(e.WorkspaceID)
	})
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
