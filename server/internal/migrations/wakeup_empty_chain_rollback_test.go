package migrations

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWakeupEmptyChainRollback(t *testing.T) {
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("integration test requires Postgres at DATABASE_URL")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err = conn.Exec(ctx, `CREATE TEMP TABLE issue_wakeup (paused_reason text CONSTRAINT issue_wakeup_paused_reason_check CHECK (paused_reason IN ('max_fires','loop','rate','run_budget','weekly_run_guard')))`); err != nil {
		t.Fatal(err)
	}
	applyMigrationFile(t, ctx, conn.Conn(), "99zzz97_wakeup_empty_chain_guard.up.sql")
	if _, err = conn.Exec(ctx, `INSERT INTO issue_wakeup VALUES ('empty_chain')`); err != nil {
		t.Fatal(err)
	}
	down := readMigrationFile(t, "99zzz97_wakeup_empty_chain_guard.down.sql")
	if _, err = conn.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "Resolve empty-chain paused wakeups") {
		t.Fatalf("rollback with paused wakeup: %v", err)
	}
	var count int
	if err = conn.QueryRow(ctx, `SELECT count(*) FROM issue_wakeup WHERE paused_reason='empty_chain'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("refused rollback lost paused wakeup: count=%d err=%v", count, err)
	}
	if _, err = conn.Exec(ctx, `UPDATE issue_wakeup SET paused_reason=NULL`); err != nil {
		t.Fatal(err)
	}
	applyMigrationFile(t, ctx, conn.Conn(), "99zzz97_wakeup_empty_chain_guard.down.sql")
	if _, err = conn.Exec(ctx, `UPDATE issue_wakeup SET paused_reason='empty_chain'`); err == nil {
		t.Fatal("rollback did not restore the previous constraint")
	}
}
