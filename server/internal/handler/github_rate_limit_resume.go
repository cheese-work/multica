package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// githubRateResumeSweepInterval is how often due resumes are looked for. The
// wake lands within one interval of reset + jitter.
const githubRateResumeSweepInterval = 15 * time.Second

// ReportTaskGitHubRateLimit records that a run hit a GitHub rate limit that
// resets at reset_at (CHE-12263). The server then wakes the issue's agent after
// the reset; the issue keeps its status and owner.
func (h *Handler) ReportTaskGitHubRateLimit(w http.ResponseWriter, r *http.Request) {
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	var req struct {
		ResetAt time.Time `json:"reset_at"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.ResetAt.IsZero() {
		writeError(w, http.StatusBadRequest, "reset_at is required (RFC 3339)")
		return
	}
	row, err := h.TaskService.ScheduleGitHubRateLimitResume(r.Context(), parseUUID(workspaceID), task, req.ResetAt, time.Now())
	if err != nil {
		slog.Warn("schedule github rate limit resume failed", "task_id", uuidToString(task.ID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to schedule resume")
		return
	}
	if row == nil { // a run with no issue has nothing to resume
		writeJSON(w, http.StatusOK, map[string]any{"scheduled": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scheduled": true, "wake_at": row.WakeAt.Time.UTC()})
}

// ListGitHubRateLimitResumes returns the issues waiting for a GitHub rate limit
// to reset, for the "Waiting for GitHub rate limit reset" indicator (CHE-12265).
func (h *Handler) ListGitHubRateLimitResumes(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.workspaceMember(w, r, workspaceID); !ok {
		return
	}
	hidden, ok := h.requestHiddenProjects(w, r, workspaceID)
	if !ok {
		return
	}
	rows, err := h.Queries.ListPendingGitHubRateLimitResumes(r.Context(), db.ListPendingGitHubRateLimitResumesParams{WorkspaceID: parseUUID(workspaceID), HiddenProjectIds: hidden.Param()})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list rate limit resumes")
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, map[string]any{"issue_id": uuidToString(row.IssueID), "reset_at": row.ResetAt.Time.UTC(), "wake_at": row.WakeAt.Time.UTC()})
	}
	writeJSON(w, http.StatusOK, out)
}

// RunGitHubRateResumeSweeper wakes issues whose rate limit has reset, until ctx ends.
func (h *Handler) RunGitHubRateResumeSweeper(ctx context.Context) {
	ticker := time.NewTicker(githubRateResumeSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := h.TaskService.WakeDueGitHubRateLimitResumes(ctx, time.Now(), cheeseStopPrefix)
			if err != nil {
				slog.Warn("github rate limit resume sweep failed", "error", err)
			} else if n > 0 {
				slog.Info("github rate limit resume woke issues", "woken", n)
			}
		}
	}
}
