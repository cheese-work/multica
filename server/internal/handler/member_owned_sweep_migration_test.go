package handler

import (
	"context"
	"os"
	"testing"
)

func TestMemberOwnedSweepMigration(t *testing.T) {
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE workspace (slug text, settings jsonb) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workspace VALUES ('cheese-work', '{}'), ('other', '{}')`); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/99zzzz23_member_owned_sweep.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	var cheeseMode, otherMode *string
	if err := tx.QueryRow(ctx, `SELECT settings->'member_owned_sweep'->>'mode' FROM workspace WHERE slug = 'cheese-work'`).Scan(&cheeseMode); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT settings->'member_owned_sweep'->>'mode' FROM workspace WHERE slug = 'other'`).Scan(&otherMode); err != nil {
		t.Fatal(err)
	}
	if cheeseMode == nil || *cheeseMode != "on" || otherMode != nil {
		t.Fatalf("migration modes: cheese=%v other=%v", cheeseMode, otherMode)
	}
	if _, err := tx.Exec(ctx, `UPDATE workspace SET settings = '{"member_owned_sweep":{"mode":"off"}}' WHERE slug = 'cheese-work'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT settings->'member_owned_sweep'->>'mode' FROM workspace WHERE slug = 'cheese-work'`).Scan(&cheeseMode); err != nil {
		t.Fatal(err)
	}
	if cheeseMode == nil || *cheeseMode != "off" {
		t.Fatalf("replay overwrote the saved mode: %v", cheeseMode)
	}
}
