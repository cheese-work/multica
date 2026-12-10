package handler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func readOnlyTestQueries(t *testing.T) *db.Queries {
	t.Helper()

	config := testPool.Config().Copy()
	config.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatalf("open read-only test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("ping read-only test pool: %v", err)
	}
	return db.New(pool)
}

func TestWorkflowCandidateCoreR1(t *testing.T) {
	ctx := context.Background()
	workspaceID := dbfx.Workspace(t, "Candidate core R1", fmt.Sprintf("candidate-core-r1-%d", time.Now().UnixNano()))
	workspaceUUID := parseUUID(workspaceID)
	if rows := dbfx.Count(t, "SELECT count(*) FROM issue_status WHERE workspace_id = $1", workspaceID); rows != 0 {
		t.Fatalf("fresh workspace has %d issue_status rows before the read", rows)
	}

	if _, err := loadWorkflowStatusCatalog(ctx, readOnlyTestQueries(t), workspaceUUID); err != nil {
		t.Fatalf("load status catalog through the read-only pool: %v", err)
	}
	if rows := dbfx.Count(t, "SELECT count(*) FROM issue_status WHERE workspace_id = $1", workspaceID); rows != 0 {
		t.Fatalf("catalog read created %d issue_status rows", rows)
	}
}
