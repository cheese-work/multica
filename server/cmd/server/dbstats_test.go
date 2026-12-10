package main

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// resolvedPoolConfig runs the production pool policy without opening a
// connection.
func resolvedPoolConfig(t *testing.T, dbURL, envMax, envMin string, sizing dbPoolSizing) *pgxpool.Config {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if envMax != "" {
		t.Setenv(sizing.maxConnsEnv, envMax)
	}
	if envMin != "" {
		t.Setenv(sizing.minConnsEnv, envMin)
	}
	applyPoolSizing(cfg, dbURL, sizing)
	return cfg
}

func resolvedPoolSizing(t *testing.T, dbURL, envMax, envMin string, sizing dbPoolSizing) (max, min int32) {
	cfg := resolvedPoolConfig(t, dbURL, envMax, envMin, sizing)
	return cfg.MaxConns, cfg.MinConns
}

func resolvedPrimaryPoolSizing(t *testing.T, dbURL, envMax, envMin string) (max, min int32) {
	return resolvedPoolSizing(t, dbURL, envMax, envMin, primaryPoolSizing)
}

func TestPoolSizing_URLParamsHonoredWhenEnvUnset(t *testing.T) {
	url := "postgres://u:p@h/db?sslmode=disable&pool_max_conns=40&pool_min_conns=8"
	max, min := resolvedPrimaryPoolSizing(t, url, "", "")
	if max != 40 || min != 8 {
		t.Fatalf("URL params should win when env unset; got max=%d min=%d", max, min)
	}
}

func TestPoolSizing_EnvOverridesURL(t *testing.T) {
	url := "postgres://u:p@h/db?sslmode=disable&pool_max_conns=40&pool_min_conns=8"
	max, min := resolvedPrimaryPoolSizing(t, url, "100", "20")
	if max != 100 || min != 20 {
		t.Fatalf("env should win over URL; got max=%d min=%d", max, min)
	}
}

func TestPoolSizing_PartialURLParam(t *testing.T) {
	// Only pool_max_conns is set in URL — pool_min_conns should fall back to
	// the code default, not pgx's built-in default (which would be 0).
	url := "postgres://u:p@h/db?sslmode=disable&pool_max_conns=40"
	max, min := resolvedPrimaryPoolSizing(t, url, "", "")
	if max != 40 {
		t.Fatalf("URL pool_max_conns should be honored; got max=%d", max)
	}
	if min != defaultMinConns {
		t.Fatalf("min should default; got min=%d, want %d", min, defaultMinConns)
	}
}

func TestPoolSizing_InvalidEnvFallsBackToCodeDefault(t *testing.T) {
	// Invalid env value with no URL pool param → code default, NOT pgx's
	// built-in 4. This is the regression that was fixed; pinning it here
	// so we don't silently fall back to the bad value again.
	max, min := resolvedPrimaryPoolSizing(t, "postgres://u:p@h/db?sslmode=disable", "not-a-number", "")
	if max != defaultMaxConns {
		t.Fatalf("invalid env should fall back to code default; got max=%d, want %d", max, defaultMaxConns)
	}
	if min != defaultMinConns {
		t.Fatalf("got min=%d, want %d", min, defaultMinConns)
	}
}

func TestPoolSizing_InvalidEnvFallsBackToURLParam(t *testing.T) {
	// Invalid env value with a URL pool param → URL param wins, NOT pgx
	// default. This is what makes the precedence chain end at "URL or code
	// default" rather than at "pgx default" on misconfiguration.
	url := "postgres://u:p@h/db?sslmode=disable&pool_max_conns=40"
	max, _ := resolvedPrimaryPoolSizing(t, url, "not-a-number", "")
	if max != 40 {
		t.Fatalf("invalid env should fall back to URL param; got max=%d, want 40", max)
	}
}

func TestReplicaPoolSizingHasIndependentSafeDefaults(t *testing.T) {
	max, min := resolvedPoolSizing(
		t,
		"postgres://u:p@replica/db?sslmode=disable",
		"",
		"",
		replicaPoolSizing,
	)
	if max != defaultReplicaMaxConns || min != 0 {
		t.Fatalf("replica defaults = %d/%d, want %d/0", max, min, defaultReplicaMaxConns)
	}
}

func TestReplicaPoolSizingAllowsExplicitZeroMinimum(t *testing.T) {
	max, min := resolvedPoolSizing(
		t,
		"postgres://u:p@replica/db?sslmode=disable&pool_max_conns=12&pool_min_conns=3",
		"8",
		"0",
		replicaPoolSizing,
	)
	if max != 8 || min != 0 {
		t.Fatalf("replica sizing = %d/%d, want 8/0", max, min)
	}
}

func TestReplicaPoolEnforcesReadOnlyAndShortConnectionLifetime(t *testing.T) {
	cfg := resolvedPoolConfig(
		t,
		"postgres://u:p@replica/db?sslmode=disable",
		"",
		"",
		replicaPoolSizing,
	)
	if !sameValidateConnect(
		cfg.ConnConfig.Config.ValidateConnect,
		pgconn.ValidateConnectTargetSessionAttrsReadOnly,
	) {
		t.Fatal("replica ValidateConnect does not enforce target_session_attrs=read-only")
	}
	if cfg.MaxConnLifetime != defaultReplicaMaxConnLifetime {
		t.Fatalf("replica max lifetime = %s, want %s", cfg.MaxConnLifetime, defaultReplicaMaxConnLifetime)
	}
}

func TestReplicaPoolPreservesStricterStandbyValidation(t *testing.T) {
	cfg := resolvedPoolConfig(
		t,
		"postgres://u:p@replica/db?sslmode=disable&target_session_attrs=standby",
		"",
		"",
		replicaPoolSizing,
	)
	if !sameValidateConnect(
		cfg.ConnConfig.Config.ValidateConnect,
		pgconn.ValidateConnectTargetSessionAttrsStandby,
	) {
		t.Fatal("replica ValidateConnect replaced target_session_attrs=standby")
	}
}

func TestReplicaPoolOverridesWritableValidation(t *testing.T) {
	cfg := resolvedPoolConfig(
		t,
		"postgres://u:p@replica/db?sslmode=disable&target_session_attrs=read-write",
		"",
		"",
		replicaPoolSizing,
	)
	if !sameValidateConnect(
		cfg.ConnConfig.Config.ValidateConnect,
		pgconn.ValidateConnectTargetSessionAttrsReadOnly,
	) {
		t.Fatal("replica ValidateConnect accepted target_session_attrs=read-write")
	}
}

func TestReplicaPoolOverridesPreferStandbyValidation(t *testing.T) {
	cfg := resolvedPoolConfig(
		t,
		"postgres://u:p@replica/db?sslmode=disable&target_session_attrs=prefer-standby",
		"",
		"",
		replicaPoolSizing,
	)
	if !sameValidateConnect(
		cfg.ConnConfig.Config.ValidateConnect,
		pgconn.ValidateConnectTargetSessionAttrsReadOnly,
	) {
		t.Fatal("replica ValidateConnect accepted target_session_attrs=prefer-standby")
	}
}

func TestReplicaPoolHonorsExplicitConnectionLifetime(t *testing.T) {
	cfg := resolvedPoolConfig(
		t,
		"postgres://u:p@replica/db?sslmode=disable&pool_max_conn_lifetime=11m",
		"",
		"",
		replicaPoolSizing,
	)
	if cfg.MaxConnLifetime != 11*time.Minute {
		t.Fatalf("replica max lifetime = %s, want 11m", cfg.MaxConnLifetime)
	}
}

// CHE-7639 PR 2: the primary pool trims pgx's per-connection prepared
// statement cache (default 512) to the A/B winner. The replica keeps pgx's
// default, and an explicit statement_cache_capacity URL param wins.
const (
	pgxDefaultStatementCacheCapacity = 512
	wantPrimaryStatementCacheCap     = 128
)

func TestPrimaryPoolDefaultsStatementCacheCapacity(t *testing.T) {
	cfg := resolvedPoolConfig(t, "postgres://u:p@primary/db?sslmode=disable", "", "", primaryPoolSizing)
	if got := cfg.ConnConfig.StatementCacheCapacity; got != wantPrimaryStatementCacheCap {
		t.Fatalf("primary StatementCacheCapacity = %d, want %d", got, wantPrimaryStatementCacheCap)
	}
}

func TestPrimaryPoolStatementCacheCapacityURLParamWins(t *testing.T) {
	cfg := resolvedPoolConfig(t, "postgres://u:p@primary/db?sslmode=disable&statement_cache_capacity=300", "", "", primaryPoolSizing)
	if got := cfg.ConnConfig.StatementCacheCapacity; got != 300 {
		t.Fatalf("primary StatementCacheCapacity = %d, want 300 from the URL param", got)
	}
}

func TestPrimaryPoolStatementCacheCapacityURLParamMayRestorePgxDefault(t *testing.T) {
	cfg := resolvedPoolConfig(t, "postgres://u:p@primary/db?sslmode=disable&statement_cache_capacity=512", "", "", primaryPoolSizing)
	if got := cfg.ConnConfig.StatementCacheCapacity; got != pgxDefaultStatementCacheCapacity {
		t.Fatalf("primary StatementCacheCapacity = %d, want %d from the URL param", got, pgxDefaultStatementCacheCapacity)
	}
}

func TestReplicaPoolKeepsPgxStatementCacheCapacity(t *testing.T) {
	cfg := resolvedPoolConfig(t, "postgres://u:p@replica/db?sslmode=disable", "", "", replicaPoolSizing)
	if got := cfg.ConnConfig.StatementCacheCapacity; got != pgxDefaultStatementCacheCapacity {
		t.Fatalf("replica StatementCacheCapacity = %d, want pgx default %d", got, pgxDefaultStatementCacheCapacity)
	}
}

func TestPrimaryPoolSetsLifecycleBoundsAndJITOffByDefault(t *testing.T) {
	t.Setenv(databaseJITEnv, "")
	t.Setenv(primaryPoolSizing.maxConnIdleTimeEnv, "")
	t.Setenv(primaryPoolSizing.maxConnLifetimeEnv, "")
	t.Setenv(primaryPoolSizing.maxConnLifetimeJitterEnv, "")

	cfg := resolvedPoolConfig(t, "postgres://u:p@primary/db?sslmode=disable", "", "", primaryPoolSizing)
	if cfg.MaxConnIdleTime != 5*time.Minute {
		t.Fatalf("MaxConnIdleTime = %s, want 5m", cfg.MaxConnIdleTime)
	}
	if cfg.MaxConnLifetime != 20*time.Minute {
		t.Fatalf("MaxConnLifetime = %s, want 20m", cfg.MaxConnLifetime)
	}
	if cfg.MaxConnLifetimeJitter != 2*time.Minute {
		t.Fatalf("MaxConnLifetimeJitter = %s, want 2m", cfg.MaxConnLifetimeJitter)
	}
	if cfg.MinConns != 5 || cfg.MaxConns != 25 {
		t.Fatalf("MinConns/MaxConns = %d/%d, want 5/25", cfg.MinConns, cfg.MaxConns)
	}
	if cfg.ConnConfig.StatementCacheCapacity != 128 {
		t.Fatalf("StatementCacheCapacity = %d, want 128", cfg.ConnConfig.StatementCacheCapacity)
	}
	if got := cfg.ConnConfig.Config.RuntimeParams["jit"]; got != "off" {
		t.Fatalf("RuntimeParams[jit] = %q, want off", got)
	}
}

func TestReplicaPoolSetsJITOffByDefault(t *testing.T) {
	t.Setenv(databaseJITEnv, "")
	cfg := resolvedPoolConfig(t, "postgres://u:p@replica/db?sslmode=disable", "", "", replicaPoolSizing)
	if got := cfg.ConnConfig.Config.RuntimeParams["jit"]; got != "off" {
		t.Fatalf("replica RuntimeParams[jit] = %q, want off", got)
	}
}

func TestPrimaryPoolLifecycleAndJITOverrides(t *testing.T) {
	t.Run("url params honored when env unset", func(t *testing.T) {
		t.Setenv(databaseJITEnv, "")
		cfg := resolvedPoolConfig(
			t,
			"postgres://u:p@primary/db?sslmode=disable&pool_max_conn_idle_time=9m&pool_max_conn_lifetime=45m&pool_max_conn_lifetime_jitter=4m&jit=on",
			"", "", primaryPoolSizing,
		)
		if cfg.MaxConnIdleTime != 9*time.Minute {
			t.Fatalf("MaxConnIdleTime = %s, want 9m", cfg.MaxConnIdleTime)
		}
		if cfg.MaxConnLifetime != 45*time.Minute {
			t.Fatalf("MaxConnLifetime = %s, want 45m", cfg.MaxConnLifetime)
		}
		if cfg.MaxConnLifetimeJitter != 4*time.Minute {
			t.Fatalf("MaxConnLifetimeJitter = %s, want 4m", cfg.MaxConnLifetimeJitter)
		}
		if got := cfg.ConnConfig.Config.RuntimeParams["jit"]; got != "on" {
			t.Fatalf("RuntimeParams[jit] = %q, want on", got)
		}
	})

	t.Run("url options jit preserved while unrelated options keep jit off", func(t *testing.T) {
		t.Setenv(databaseJITEnv, "")
		withJIT := resolvedPoolConfig(t, "postgres://u:p@primary/db?sslmode=disable&options=-c%20jit%3Don", "", "", primaryPoolSizing)
		if _, exists := withJIT.ConnConfig.Config.RuntimeParams["jit"]; exists {
			t.Fatalf("expected RuntimeParams[jit] unset when options sets jit, got %q", withJIT.ConnConfig.Config.RuntimeParams["jit"])
		}
		if got := withJIT.ConnConfig.Config.RuntimeParams["options"]; got != "-c jit=on" {
			t.Fatalf("RuntimeParams[options] = %q, want -c jit=on", got)
		}

		withoutJIT := resolvedPoolConfig(t, "postgres://u:p@primary/db?sslmode=disable&options=-c%20statement_timeout%3D5000", "", "", primaryPoolSizing)
		if got := withoutJIT.ConnConfig.Config.RuntimeParams["jit"]; got != "off" {
			t.Fatalf("RuntimeParams[jit] = %q, want off when options does not set jit", got)
		}
	})

	t.Run("env overrides url and defaults, invalid env falls back", func(t *testing.T) {
		t.Setenv(databaseJITEnv, "on")
		t.Setenv(primaryPoolSizing.maxConnIdleTimeEnv, "3m")
		t.Setenv(primaryPoolSizing.maxConnLifetimeEnv, "15m")
		t.Setenv(primaryPoolSizing.maxConnLifetimeJitterEnv, "90s")
		cfg := resolvedPoolConfig(
			t,
			"postgres://u:p@primary/db?sslmode=disable&pool_max_conn_idle_time=9m&pool_max_conn_lifetime=45m&jit=off",
			"", "", primaryPoolSizing,
		)
		if cfg.MaxConnIdleTime != 3*time.Minute || cfg.MaxConnLifetime != 15*time.Minute || cfg.MaxConnLifetimeJitter != 90*time.Second {
			t.Fatalf("env lifecycle overrides = %s/%s/%s, want 3m/15m/1m30s", cfg.MaxConnIdleTime, cfg.MaxConnLifetime, cfg.MaxConnLifetimeJitter)
		}
		if got := cfg.ConnConfig.Config.RuntimeParams["jit"]; got != "on" {
			t.Fatalf("RuntimeParams[jit] = %q, want on from DATABASE_JIT", got)
		}

		t.Setenv(databaseJITEnv, "bogus")
		t.Setenv(primaryPoolSizing.maxConnIdleTimeEnv, "0s")
		t.Setenv(primaryPoolSizing.maxConnLifetimeEnv, "bad")
		t.Setenv(primaryPoolSizing.maxConnLifetimeJitterEnv, "-5s")
		fallback := resolvedPoolConfig(t, "postgres://u:p@primary/db?sslmode=disable", "", "", primaryPoolSizing)
		if fallback.MaxConnIdleTime != 5*time.Minute || fallback.MaxConnLifetime != 20*time.Minute || fallback.MaxConnLifetimeJitter != 2*time.Minute {
			t.Fatalf("invalid env fallback = %s/%s/%s, want 5m/20m/2m", fallback.MaxConnIdleTime, fallback.MaxConnLifetime, fallback.MaxConnLifetimeJitter)
		}
		if got := fallback.ConnConfig.Config.RuntimeParams["jit"]; got != "off" {
			t.Fatalf("invalid DATABASE_JIT fallback = %q, want off", got)
		}
	})
}

func TestNewDBPoolAppliesJITDefaultAndOverridesLive(t *testing.T) {
	baseURL := os.Getenv("DATABASE_URL")
	if baseURL == "" {
		t.Skip("DATABASE_URL not set; skipping live Postgres SHOW jit check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	probe, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Skipf("postgres unreachable for %s: %v", baseURL, err)
	}
	if err := probe.Ping(ctx); err != nil {
		probe.Close()
		t.Skipf("postgres unreachable for %s: %v", baseURL, err)
	}
	probe.Close()

	showJIT := func(t *testing.T, dbURL string) string {
		t.Helper()
		pool, err := newDBPool(ctx, dbURL, 5*time.Second)
		if err != nil {
			t.Fatalf("newDBPool(%s): %v", dbURL, err)
		}
		defer pool.Close()
		var got string
		if err := pool.QueryRow(ctx, "SHOW jit").Scan(&got); err != nil {
			t.Fatalf("SHOW jit: %v", err)
		}
		return got
	}

	withParam := func(rawURL, key, val string) string {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("parse DATABASE_URL: %v", err)
		}
		q := u.Query()
		q.Set(key, val)
		// pgx preserves '+' literally in query values, so encode spaces as %20.
		u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
		return u.String()
	}

	t.Setenv(databaseJITEnv, "")
	if got := showJIT(t, baseURL); got != "off" {
		t.Fatalf("default SHOW jit = %q, want off", got)
	}
	if got := showJIT(t, withParam(baseURL, "jit", "on")); got != "on" {
		t.Fatalf("URL jit=on SHOW jit = %q, want on", got)
	}
	if got := showJIT(t, withParam(baseURL, "options", "-c jit=on")); got != "on" {
		t.Fatalf("URL options=-c jit=on SHOW jit = %q, want on", got)
	}

	t.Setenv(databaseJITEnv, "on")
	if got := showJIT(t, baseURL); got != "on" {
		t.Fatalf("DATABASE_JIT=on SHOW jit = %q, want on", got)
	}
}
