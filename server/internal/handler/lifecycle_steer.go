package handler

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Graceful-stop steering (CHE-12024). When a machine drains or pauses, every
// running steer-capable turn on it gets one system message asking the agent to
// checkpoint. It reuses the live supplement path, so a runtime that cannot take
// additional input (no task-supplement capability) is skipped, never hung on.

const (
	gracefulStopKindDrain = "graceful-stop-drain"
	// gracefulStopKindUser marks a drain a member asked for (CHE-12569). It is
	// a separate kind from the machine drain, so one does not mask the other.
	gracefulStopKindUser = "graceful-stop-user"
	defaultGracefulGrace = 120 * time.Second
	gracefulGraceEnv     = "MULTICA_GRACEFUL_STOP_GRACE"
)

// gracefulStopGrace is the window an agent gets to wind down. Zero disables
// the steering (rollback switch). A malformed value falls back to the default.
func gracefulStopGrace() time.Duration {
	v, ok := os.LookupEnv(gracefulGraceEnv)
	if !ok || v == "" {
		return defaultGracefulGrace
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return defaultGracefulGrace
	}
	return d
}

func gracefulStopMessage(reason string, grace time.Duration) string {
	return fmt.Sprintf("System notice: %s. Wind down within %s: post a checkpoint comment "+
		"(progress so far and the exact next step), save or attach partial artifacts, "+
		"commit WIP cleanly if applicable, and arm a continuation wakeup. Do not start new work.",
		reason, grace.Round(time.Second))
}

// SteerMachineGracefulStop sends the graceful-stop message to every running
// steerable turn on the machine, once per turn, and returns how many it reached.
func (h *Handler) SteerMachineGracefulStop(ctx context.Context, ownerID pgtype.UUID, daemonID, reason string) int {
	grace := gracefulStopGrace()
	if grace == 0 {
		return 0
	}
	rows, err := h.Queries.SteerRunningTasksOnMachine(ctx, db.SteerRunningTasksOnMachineParams{
		Kind: gracefulStopKindDrain, MachineOwnerID: ownerID, DaemonID: daemonID,
		Content: gracefulStopMessage(reason, grace),
	})
	if err != nil {
		slog.Warn("graceful-stop steering failed", "daemon_id", daemonID, "error", err)
		return 0
	}
	if h.DaemonTaskSupplement != nil {
		for _, row := range rows {
			h.DaemonTaskSupplement.NotifyTaskSupplementAvailable(uuidToString(row.RuntimeID), uuidToString(row.TaskID))
		}
	}
	return len(rows)
}
