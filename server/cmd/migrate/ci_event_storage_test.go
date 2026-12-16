package main

import (
	"context"
	"testing"
	"time"
)

// Old and new binaries may both run while the expand migration is applied.
// The mirror must include old writes, labels, and deletions across rollback.
func TestCIEventStorageRollingUpgradeAndRollback(t *testing.T) {
	base := openTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	schema := createScratchSchema(t, ctx, base, "ci_event_storage_")
	pool := openTestPoolWithSearchPath(t, schema)
	_, err := pool.Exec(ctx, `CREATE TABLE system1_observation (
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid NOT NULL,
		kind text NOT NULL, subject_id uuid NOT NULL, class text NOT NULL,
		decision_source text, inputs jsonb NOT NULL DEFAULT '{}', predicted_key text,
		predicted_confidence real, predicted_precedents integer, predicted_at timestamptz,
		choice_key text, outcome_label text, time_to_green_ms bigint, labeled_at timestamptz,
		reversed_at timestamptz, created_at timestamptz NOT NULL DEFAULT clock_timestamp())`)
	if err != nil {
		t.Fatal(err)
	}
	const ws = "11111111-1111-1111-1111-111111111111"
	const oldSubject = "22222222-2222-2222-2222-222222222222"
	const newSubject = "33333333-3333-3333-3333-333333333333"
	if _, err := pool.Exec(ctx, `INSERT INTO system1_observation (workspace_id,kind,subject_id,class) VALUES ($1,'ci_event',$2,'old')`, ws, oldSubject); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, readWakeupMigration(t, "99zzzz24_ci_event_storage", "up")); err != nil {
		t.Fatal(err)
	}
	writeDone := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `INSERT INTO system1_observation (workspace_id,kind,subject_id,class) VALUES ($1,'ci_event',$2,'new')`, ws, newSubject)
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		t.Fatalf("legacy write crossed uncommitted migration: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE system1_observation SET outcome_label='rerun_green' WHERE subject_id=$1`, newSubject); err != nil {
		t.Fatal(err)
	}
	var count int
	var label string
	if err := pool.QueryRow(ctx, `SELECT count(*), max(coalesce(outcome_label,'')) FROM ci_event WHERE workspace_id=$1`, ws).Scan(&count, &label); err != nil || count != 2 || label != "rerun_green" {
		t.Fatalf("mirror after backfill and old write = %d/%q, %v", count, label, err)
	}
	if _, err := pool.Exec(ctx, readWakeupMigration(t, "99zzzz24_ci_event_storage", "down")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM system1_observation WHERE subject_id=$1`, oldSubject); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ci_event WHERE workspace_id=$1`, ws).Scan(&count); err != nil || count != 1 {
		t.Fatalf("mirror after rollback/delete = %d, %v", count, err)
	}
	if _, err := pool.Exec(ctx, readWakeupMigration(t, "99zzzz24_ci_event_storage", "up")); err != nil {
		t.Fatalf("replay: %v", err)
	}
}
