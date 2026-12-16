package migrations

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Table first, then its single concurrent index (repo rule).
var workflowDispatchDecisionMigrations = []string{
	"9999982_workflow_dispatch_decision",
	"9999983_workflow_dispatch_decision_workspace_index",
}

func TestWorkflowDispatchDecisionSchema(test *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		test.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	schema := "dispatch_decision_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		test.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			test.Error(err)
		}
	})
	for _, migration := range workflowDispatchDecisionMigrations {
		applyMigrationFile(test, ctx, pool, migration+".up.sql")
	}

	workspace, issue, agent := uuid.New(), uuid.New(), uuid.New()
	insert := func(revision int64, reason string) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO workflow_dispatch_decision (workspace_id, issue_id, handoff_revision, original_agent_id, step, reason, observed_at)
			VALUES ($1, $2, $3, $4, 'in_progress', $5, now())`, workspace, issue, revision, agent, reason)
		return err
	}
	pgCode := func(err error) string {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) {
			return pgError.Code
		}
		return ""
	}
	// No foreign keys: historic identities need no live agent, issue or workspace row.
	if err := insert(1, "provider_breaker_hold"); err != nil {
		test.Fatalf("insert with historic identities: %v", err)
	}
	if code := pgCode(insert(1, "no_healthy_fallback")); code != "23505" {
		test.Fatalf("second decision at one (issue, revision) = %q, want unique violation", code)
	}
	if err := insert(2, "provider_diversity_not_satisfiable"); err != nil {
		test.Fatalf("distinct revision keeps distinct history: %v", err)
	}
	if code := pgCode(insert(3, "made_up")); code != "23514" {
		test.Fatalf("unknown reason = %q, want check violation", code)
	}
	var constraints int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'workflow_dispatch_decision'::regclass AND contype = 'f'`).Scan(&constraints); err != nil {
		test.Fatal(err)
	}
	if constraints != 0 {
		test.Fatalf("foreign keys = %d, want none (repository policy)", constraints)
	}
	var indexes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = $1 AND indexname = 'idx_workflow_dispatch_decision_workspace_observed'`, schema).Scan(&indexes); err != nil {
		test.Fatal(err)
	}
	if indexes != 1 {
		test.Fatalf("workspace index present = %d, want 1", indexes)
	}
	// Down removes the table and the index; up applies again cleanly.
	for i := len(workflowDispatchDecisionMigrations) - 1; i >= 0; i-- {
		applyMigrationFile(test, ctx, pool, workflowDispatchDecisionMigrations[i]+".down.sql")
	}
	var present bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('workflow_dispatch_decision') IS NOT NULL`).Scan(&present); err != nil {
		test.Fatal(err)
	}
	if present {
		test.Fatal("table survived the down migrations")
	}
	for _, migration := range workflowDispatchDecisionMigrations {
		applyMigrationFile(test, ctx, pool, migration+".up.sql")
	}
}
