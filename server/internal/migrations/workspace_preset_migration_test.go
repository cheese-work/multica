package migrations

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var workspacePresetMigrations = []string{
	"99zzzza0_workspace_preset",
	"99zzzza1_workspace_preset_name_uq",
	"99zzzza2_workspace_preset_one_default_uq",
}

// TestWorkspacePresetMigrationRoundTrip applies the workspace_preset migrations
// to an empty scratch database, rolls them back, and applies them again. The
// catalog dump after the rollback must equal the dump before, and the dump
// after the second apply must equal the first.
func TestWorkspacePresetMigrationRoundTrip(t *testing.T) {
	adminURL := os.Getenv("DATABASE_URL")
	if adminURL == "" {
		t.Skip("integration test requires Postgres at DATABASE_URL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	// Registered before the drop below, so it runs after it (cleanups run last
	// in, first out): the drop needs the admin pool open.
	t.Cleanup(admin.Close)

	scratch := fmt.Sprintf("wp_roundtrip_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+scratch); err != nil {
		t.Fatalf("create scratch database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+scratch+" WITH (FORCE)"); err != nil {
			t.Errorf("drop scratch database %s: %v", scratch, err)
		}
	})

	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	u.Path = "/" + scratch
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("connect to scratch database: %v", err)
	}
	defer pool.Close()

	// gen_random_uuid() is core since PG 13; pgcrypto is what 001 installs.
	apply := func(direction string, versions []string) {
		t.Helper()
		for _, v := range versions {
			applyMigrationFile(t, ctx, pool, v+"."+direction+".sql")
		}
	}
	reversed := make([]string, len(workspacePresetMigrations))
	for i, v := range workspacePresetMigrations {
		reversed[len(reversed)-1-i] = v
	}
	dump := func() string {
		t.Helper()
		var cols, idx []string
		rows, err := pool.Query(ctx, `
			SELECT column_name || ' ' || data_type || ' null=' || is_nullable || ' default=' || COALESCE(column_default, '')
			FROM information_schema.columns WHERE table_name = 'workspace_preset' ORDER BY ordinal_position`)
		if err != nil {
			t.Fatalf("dump columns: %v", err)
		}
		for rows.Next() {
			var s string
			rows.Scan(&s)
			cols = append(cols, s)
		}
		rows.Close()
		rows, err = pool.Query(ctx, `SELECT indexdef FROM pg_indexes WHERE tablename = 'workspace_preset' ORDER BY indexname`)
		if err != nil {
			t.Fatalf("dump indexes: %v", err)
		}
		for rows.Next() {
			var s string
			rows.Scan(&s)
			idx = append(idx, s)
		}
		rows.Close()
		return strings.Join(cols, "\n") + "\n--\n" + strings.Join(idx, "\n")
	}

	before := dump()
	if before != "\n--\n" {
		t.Fatalf("scratch database already has workspace_preset: %q", before)
	}

	apply("up", workspacePresetMigrations)
	first := dump()
	for _, want := range []string{"id uuid", "workspace_id uuid", "name text", "label text", "targets jsonb", "required_tags ARRAY", "is_default boolean", "user_edited boolean", "workspace_preset_name_uq", "workspace_preset_one_default_uq"} {
		if !strings.Contains(first, want) {
			t.Errorf("schema after up lacks %q:\n%s", want, first)
		}
	}

	ws := "00000000-0000-0000-0000-0000000000a1"
	insert := func(name string, isDefault bool) error {
		_, err := pool.Exec(ctx, `INSERT INTO workspace_preset (workspace_id, name, targets, is_default) VALUES ($1, $2, '[]', $3)`, ws, name, isDefault)
		return err
	}
	if err := insert("deep", true); err != nil {
		t.Fatalf("insert first preset: %v", err)
	}
	if err := insert("deep", false); err == nil {
		t.Error("a second preset with the same name in the workspace was accepted")
	}
	if err := insert("quick", true); err == nil {
		t.Error("a second default preset in the workspace was accepted")
	}
	if err := insert("quick", false); err != nil {
		t.Errorf("a second non-default preset was refused: %v", err)
	}

	apply("down", reversed)
	if after := dump(); after != before {
		t.Errorf("schema after down differs from before:\n%s", after)
	}
	apply("up", workspacePresetMigrations)
	if again := dump(); again != first {
		t.Errorf("schema after the second up differs from the first:\n%s\n--- want ---\n%s", again, first)
	}
}
