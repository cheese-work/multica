package main

import (
	"context"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// agentRuntimePoolVersions are the migrations of CHE-12242 (plan CHE-12193,
// step 3): the pool table, agent.pool_mode, agent.seed_key,
// agent_runtime.tags, and the two single-statement indexes.
var agentRuntimePoolVersions = []string{
	"99zzzz58_agent_runtime_pool",
	"99zzzz59_agent_seed_key_idx",
	"99zzzz60_agent_runtime_pool_runtime_idx",
}

// schemaSnapshot reads every column, constraint and index of the scratch
// schema, the same facts a schema dump holds, so two snapshots compare equal
// exactly when the two schemas are the same.
func schemaSnapshot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string) []string {
	t.Helper()
	var out []string
	rows, err := pool.Query(ctx, `
		SELECT 'column ' || table_name || '.' || column_name || ' ' || data_type
		       || ' null=' || is_nullable || ' default=' || coalesce(column_default, '')
		FROM information_schema.columns WHERE table_schema = $1
		UNION ALL
		SELECT 'constraint ' || conrelid::regclass::text || ' ' || conname || ' ' || pg_get_constraintdef(oid)
		FROM pg_constraint WHERE connamespace = $1::regnamespace
		UNION ALL
		SELECT 'index ' || tablename || ' ' || indexdef
		FROM pg_indexes WHERE schemaname = $1
		ORDER BY 1`, schema)
	if err != nil {
		t.Fatalf("read schema snapshot: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan schema snapshot: %v", err)
		}
		// The scratch schema name differs per run only through the index DDL.
		out = append(out, strings.ReplaceAll(line, schema+".", ""))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("schema snapshot rows: %v", err)
	}
	return out
}

// TestAgentRuntimePoolMigrationRoundTrip: up, roll back only the new
// migrations, up again. The schema before the first up must equal the schema
// after the rollback, and the two ups must match. Objects that existed before
// (here: a stand-in column and index on each table) must survive the rollback.
func TestAgentRuntimePoolMigrationRoundTrip(t *testing.T) {
	adminPool := openTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	schema := createScratchSchema(t, ctx, adminPool, "migrate_agent_runtime_pool_")
	pool := openTestPoolWithSearchPath(t, schema)
	for _, stmt := range []string{
		`CREATE TABLE agent (id uuid PRIMARY KEY, workspace_id uuid NOT NULL, runtime_id uuid, name text NOT NULL DEFAULT '')`,
		`CREATE INDEX agent_workspace_probe_idx ON agent (workspace_id)`,
		`CREATE TABLE agent_runtime (id uuid PRIMARY KEY, workspace_id uuid NOT NULL, provider text NOT NULL DEFAULT '')`,
		`CREATE INDEX agent_runtime_workspace_probe_idx ON agent_runtime (workspace_id)`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("create stand-in table: %v", err)
		}
	}

	lockKey := int64(rand.Uint64()&0x7fffffffffffffff) | 1
	run := func(direction string) {
		t.Helper()
		versions := agentRuntimePoolVersions
		if direction == "down" {
			versions = []string{
				agentRuntimePoolVersions[2], agentRuntimePoolVersions[1], agentRuntimePoolVersions[0],
			}
		}
		if err := runMigrations(ctx, pool, runOptions{
			Direction:             direction,
			Files:                 realMigrationFiles(t, versions, direction),
			SchemaMigrationsTable: schema + ".schema_migrations",
			AdvisoryLockKey:       lockKey,
			Hooks:                 hooksForDirection(direction),
		}); err != nil {
			t.Fatalf("migrate %s: %v", direction, err)
		}
	}

	before := schemaSnapshot(t, ctx, pool, schema)
	// The runner creates its ledger tables on the first run; ignore them.
	dropLedger := func(lines []string) []string {
		var kept []string
		for _, l := range lines {
			if !strings.Contains(l, "schema_migrations") && !strings.Contains(l, "schema_contracts") {
				kept = append(kept, l)
			}
		}
		return kept
	}
	before = dropLedger(before)

	run("up")
	firstUp := dropLedger(schemaSnapshot(t, ctx, pool, schema))
	if reflect.DeepEqual(before, firstUp) {
		t.Fatal("up changed nothing: the pool migrations did not add any object")
	}
	wantObjects := []string{
		"column agent_runtime_pool.agent_id", "column agent_runtime_pool.runtime_id",
		"column agent_runtime_pool.rank", "column agent_runtime_pool.removed_at",
		"column agent.pool_mode", "column agent.seed_key", "column agent_runtime.tags",
		"index agent ", "index agent_runtime_pool ",
	}
	joined := strings.Join(firstUp, "\n")
	for _, want := range wantObjects {
		if !strings.Contains(joined, want) {
			t.Errorf("after up, schema is missing %q", want)
		}
	}

	run("down")
	afterDown := dropLedger(schemaSnapshot(t, ctx, pool, schema))
	if !reflect.DeepEqual(before, afterDown) {
		t.Fatalf("schema after rollback differs from the schema before up:\nbefore:\n%s\nafter:\n%s",
			strings.Join(before, "\n"), strings.Join(afterDown, "\n"))
	}

	run("up")
	secondUp := dropLedger(schemaSnapshot(t, ctx, pool, schema))
	if !reflect.DeepEqual(firstUp, secondUp) {
		t.Fatalf("schema after the second up differs from the first up:\nfirst:\n%s\nsecond:\n%s",
			strings.Join(firstUp, "\n"), strings.Join(secondUp, "\n"))
	}
}

// TestAgentSeedKeyIsUniquePerWorkspace pins the seed_key contract of plan
// section 3: unique within a workspace, any number of NULLs, the same key
// allowed in another workspace.
func TestAgentSeedKeyIsUniquePerWorkspace(t *testing.T) {
	adminPool := openTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	schema := createScratchSchema(t, ctx, adminPool, "migrate_agent_seed_key_")
	pool := openTestPoolWithSearchPath(t, schema)
	for _, stmt := range []string{
		`CREATE TABLE agent (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid NOT NULL)`,
		`CREATE TABLE agent_runtime (id uuid PRIMARY KEY, workspace_id uuid NOT NULL)`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("create stand-in table: %v", err)
		}
	}
	if err := runMigrations(ctx, pool, runOptions{
		Direction:             "up",
		Files:                 realMigrationFiles(t, agentRuntimePoolVersions, "up"),
		SchemaMigrationsTable: schema + ".schema_migrations",
		AdvisoryLockKey:       int64(rand.Uint64()&0x7fffffffffffffff) | 1,
		Hooks:                 hooksForDirection("up"),
	}); err != nil {
		t.Fatalf("apply pool migrations: %v", err)
	}

	const wsA = "00000000-0000-0000-0000-0000000000a1"
	const wsB = "00000000-0000-0000-0000-0000000000b1"
	insert := func(ws string, key *string) error {
		_, err := pool.Exec(ctx, `INSERT INTO agent (workspace_id, seed_key) VALUES ($1, $2)`, ws, key)
		return err
	}
	role := "role:engineer"
	if err := insert(wsA, &role); err != nil {
		t.Fatalf("first seed_key: %v", err)
	}
	if err := insert(wsA, &role); err == nil {
		t.Fatal("duplicate seed_key in one workspace was accepted")
	}
	if err := insert(wsB, &role); err != nil {
		t.Fatalf("same seed_key in another workspace: %v", err)
	}
	if err := insert(wsA, nil); err != nil {
		t.Fatalf("first NULL seed_key: %v", err)
	}
	if err := insert(wsA, nil); err != nil {
		t.Fatalf("second NULL seed_key: %v", err)
	}
	var poolMode bool
	if err := pool.QueryRow(ctx, `SELECT pool_mode FROM agent WHERE seed_key IS NULL LIMIT 1`).Scan(&poolMode); err != nil || poolMode {
		t.Fatalf("pool_mode must default to false: %v, %v", poolMode, err)
	}
}
