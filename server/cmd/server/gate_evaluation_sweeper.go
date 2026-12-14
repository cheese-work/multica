package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// gateEvaluationRetention is how long workflow_gate_evaluation rows are kept
// (CHE-10255): long enough for a shadow window and its compare, short enough
// that the table stays a working set.
const gateEvaluationRetention = 30 * 24 * time.Hour

// gateEvaluationSweepInterval paces the cleanup; rows only need to be gone
// within a day of their age.
const gateEvaluationSweepInterval = 6 * time.Hour

// sweepGateEvaluations deletes the evidence rows older than the retention and
// reports how many it removed.
func sweepGateEvaluations(ctx context.Context, q *db.Queries, now time.Time) (int64, error) {
	return q.DeleteExpiredWorkflowGateEvaluations(ctx, pgtype.Timestamptz{Time: now.Add(-gateEvaluationRetention), Valid: true})
}

func runGateEvaluationSweeper(ctx context.Context, q *db.Queries) {
	ticker := time.NewTicker(gateEvaluationSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if removed, err := sweepGateEvaluations(ctx, q, time.Now()); err != nil {
				slog.Warn("gate evaluation cleanup failed", "error", err)
			} else if removed > 0 {
				slog.Info("gate evaluation cleanup completed", "count", removed)
			}
		}
	}
}
