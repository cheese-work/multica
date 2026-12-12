package handler

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// runtimeRecoveryBaseline reads the built-in runtime row before a registration
// rewrites it. A missing row or a failed read gives nil: no transition is
// detected, so recovery fails closed.
func (h *Handler) runtimeRecoveryBaseline(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, daemonID, provider string) *service.RuntimeRecoveryBaseline {
	row, err := q.GetAgentRuntimeRecoveryBaseline(ctx, db.GetAgentRuntimeRecoveryBaselineParams{
		WorkspaceID: workspaceID, DaemonID: strToText(daemonID), Provider: provider,
	})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("runtime recovery baseline unavailable", "daemon_id", daemonID, "provider", provider, "error", err)
		}
		return nil
	}
	return &service.RuntimeRecoveryBaseline{Status: row.Status, LastSeenAt: row.LastSeenAt.Time, Metadata: row.Metadata}
}

// wakeBlockedIssuesAsync runs the recovery wake off the request path so a
// registration or heartbeat never waits on the fan-out.
func (h *Handler) wakeBlockedIssuesAsync(workspaceID, runtimeID pgtype.UUID, kind, key string) {
	if h.TaskService == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		n, err := h.TaskService.WakeBlockedIssuesForRuntime(ctx, workspaceID, runtimeID, kind, key, cheeseStopPrefix)
		if err != nil {
			slog.Warn("runtime recovery wake failed", "runtime_id", util.UUIDToString(runtimeID), "transition", kind, "error", err)
			return
		}
		if n > 0 {
			slog.Info("runtime recovery woke blocked issues", "runtime_id", util.UUIDToString(runtimeID), "transition", kind, "woken", n)
		}
	}()
}
