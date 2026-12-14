package migrations

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CHE-12619: flagged workspaces move to bot mode; down reverts only those.
func TestRetireCommitAuthorAppMovesFlaggedWorkspacesToBotMode(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("integration test requires Postgres at DATABASE_URL")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	defer pool.Close()

	schema := "retire_caa_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA "+quotedSchema+" CASCADE")
	})
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire connection: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT set_config('search_path', $1, false)`, schema); err != nil {
		t.Fatalf("set search path: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		CREATE TABLE workspace (id TEXT PRIMARY KEY, settings JSONB NOT NULL DEFAULT '{}');
		INSERT INTO workspace (id, settings) VALUES
			('flag-only',        '{"commit_author_app":true,"compact_prompt":"keep"}'),
			('flag-host',        '{"commit_author_app":true,"agent_git_identity_mode":"host"}'),
			('flag-and-bot',     '{"commit_author_app":true,"agent_git_identity_mode":"bot"}'),
			('flag-off',         '{"commit_author_app":false}'),
			('flag-non-bool',    '{"commit_author_app":"true"}'),
			('no-flag',          '{}'),
			('bot-no-flag',      '{"agent_git_identity_mode":"bot"}');
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	load := func() map[string]map[string]any {
		t.Helper()
		rows, err := conn.Query(ctx, `SELECT id, settings FROM workspace`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]map[string]any{}
		for rows.Next() {
			var id string
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			out[id] = m
		}
		return out
	}
	mode := func(m map[string]any) any { return m["agent_git_identity_mode"] }

	if _, err := conn.Exec(ctx, readMigrationFile(t, "99zzzz83_retire_commit_author_app.up.sql")); err != nil {
		t.Fatalf("apply up: %v", err)
	}
	got := load()
	for id, want := range map[string]any{"flag-only": "bot", "flag-host": "bot", "flag-and-bot": "bot", "bot-no-flag": "bot"} {
		if mode(got[id]) != want {
			t.Errorf("%s mode = %v, want %v", id, mode(got[id]), want)
		}
	}
	for _, id := range []string{"flag-off", "flag-non-bool", "no-flag"} {
		if _, ok := got[id]["agent_git_identity_mode"]; ok {
			t.Errorf("%s was changed: %v", id, got[id])
		}
	}
	if got["flag-only"]["compact_prompt"] != "keep" || got["flag-only"]["commit_author_app"] != true {
		t.Errorf("unrelated or legacy keys changed: %v", got["flag-only"])
	}
	for id, m := range got {
		migrated := id == "flag-only" || id == "flag-host"
		if _, ok := m["commit_author_app_migrated"]; ok != migrated {
			t.Errorf("%s migrated marker present = %v, want %v", id, ok, migrated)
		}
	}

	// Idempotent: a second run changes nothing.
	if _, err := conn.Exec(ctx, readMigrationFile(t, "99zzzz83_retire_commit_author_app.up.sql")); err != nil {
		t.Fatalf("re-apply up: %v", err)
	}

	if _, err := conn.Exec(ctx, readMigrationFile(t, "99zzzz83_retire_commit_author_app.down.sql")); err != nil {
		t.Fatalf("apply down: %v", err)
	}
	got = load()
	for _, id := range []string{"flag-only", "flag-host"} {
		if mode(got[id]) != "host" {
			t.Errorf("%s mode after down = %v, want host", id, mode(got[id]))
		}
		if _, ok := got[id]["commit_author_app_migrated"]; ok {
			t.Errorf("%s keeps the marker after down", id)
		}
		if got[id]["commit_author_app"] != true {
			t.Errorf("%s lost the legacy flag after down", id)
		}
	}
	if mode(got["flag-and-bot"]) != "bot" || mode(got["bot-no-flag"]) != "bot" {
		t.Errorf("down reverted workspaces the up migration did not move: %v", got)
	}
}
