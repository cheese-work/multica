package main

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/dbstartup"
	"github.com/multica-ai/multica/server/internal/querycancel"
)

const (
	// dbStatsInterval is how often the pool stats are sampled and logged.
	// 15s lines up with the daemon heartbeat cadence so it's easy to
	// correlate with traffic patterns in the prod logs.
	dbStatsInterval = 15 * time.Second

	// defaultMaxConns / defaultMinConns are the per-pod pgxpool sizing
	// defaults. They replace pgx's built-in default of max(4, NumCPU),
	// which is far too small for our daemon-poll traffic pattern (~3800
	// acquires/s observed in prod) and was the root cause of the 3s+
	// /tasks/claim tail latency.
	//
	// The numbers follow the conventional "small pool, lots of waiters"
	// guidance for Postgres (HikariCP / PG community formula
	// `(core_count * 2) + effective_spindle_count`): 25 leaves headroom
	// for bursts and the occasional long-running query while staying well
	// below typical managed-Postgres `max_connections` ceilings when
	// multiplied across pods. MinConns=5 keeps a warm baseline so cold
	// pods don't pay handshake cost on first traffic.
	//
	// Both values are overridable via DATABASE_MAX_CONNS / DATABASE_MIN_CONNS.
	defaultMaxConns int32 = 25
	defaultMinConns int32 = 5

	// The optional replica has its own connection budget. Ten connections allow
	// a small burst of the first Dashboard aggregation workload without cloning
	// the primary's 25-connection ceiling. MinConns=0 avoids idle connections
	// before any business opts into replica reads.
	defaultReplicaMaxConns int32 = 10
	defaultReplicaMinConns int32 = 0

	// pgx validates target_session_attrs only when a connection is established.
	// Five minutes bounds how long a pooled replica connection can survive a
	// promotion without being revalidated, instead of pgx's one-hour default.
	defaultReplicaMaxConnLifetime = 5 * time.Minute

	// defaultPrimaryStatementCacheCapacity trims pgx's per-connection prepared
	// statement cache (pgx default 512) on the primary pool. Every cached
	// statement keeps its plan in that backend's CacheMemoryContext, so the
	// cache size multiplies by the pool size on the Postgres host (CHE-7639).
	// 128 won the X99 A/B against 512 and 256: backend CacheMemoryContext
	// 20.3 -> 15.4 MiB and Pss_Anon 22.9 -> 19.0 MiB on a one-pass replay of
	// the C00 query mix, with CPU not higher beyond run-to-run spread.
	// An explicit statement_cache_capacity URL param on DATABASE_URL wins.
	defaultPrimaryStatementCacheCapacity = 128

	// pgx v5.13.0 defaults to 1h MaxConnLifetime and 30m MaxConnIdleTime.
	// Tightening the primary pool bounds (5m idle, 20m lifetime + 2m jitter)
	// returns idle burst connections toward MinConns=5 and recycles per-backend
	// allocator/cache arenas without altering MaxConns=25 burst capacity.
	defaultPrimaryMaxConnIdleTime       = 5 * time.Minute
	defaultPrimaryMaxConnLifetime       = 20 * time.Minute
	defaultPrimaryMaxConnLifetimeJitter = 2 * time.Minute

	databaseJITEnv = "DATABASE_JIT"
)

var jitOptionPattern = regexp.MustCompile(`(?i)(?:^|\s|=|-)jit(?:\s|=|$)`)

type dbPoolSizing struct {
	maxConnsEnv              string
	minConnsEnv              string
	maxConnIdleTimeEnv       string
	maxConnLifetimeEnv       string
	maxConnLifetimeJitterEnv string
	defaultMaxConns          int32
	defaultMinConns          int32
	defaultMaxConnIdleTime   time.Duration
	defaultMaxConnLifetime   time.Duration
	defaultMaxConnJitter     time.Duration
	// statementCacheCapacity > 0 overrides pgx's default of 512 unless the
	// DATABASE_URL sets statement_cache_capacity. 0 leaves pgx's default.
	statementCacheCapacity int
	allowZeroMin           bool
	requireReadOnly        bool
}

var (
	primaryPoolSizing = dbPoolSizing{
		maxConnsEnv:              "DATABASE_MAX_CONNS",
		minConnsEnv:              "DATABASE_MIN_CONNS",
		maxConnIdleTimeEnv:       "DATABASE_MAX_CONN_IDLE_TIME",
		maxConnLifetimeEnv:       "DATABASE_MAX_CONN_LIFETIME",
		maxConnLifetimeJitterEnv: "DATABASE_MAX_CONN_LIFETIME_JITTER",
		defaultMaxConns:          defaultMaxConns,
		defaultMinConns:          defaultMinConns,
		defaultMaxConnIdleTime:   defaultPrimaryMaxConnIdleTime,
		defaultMaxConnLifetime:   defaultPrimaryMaxConnLifetime,
		defaultMaxConnJitter:     defaultPrimaryMaxConnLifetimeJitter,

		statementCacheCapacity: defaultPrimaryStatementCacheCapacity,
	}
	replicaPoolSizing = dbPoolSizing{
		maxConnsEnv:              "DATABASE_REPLICA_MAX_CONNS",
		minConnsEnv:              "DATABASE_REPLICA_MIN_CONNS",
		maxConnIdleTimeEnv:       "DATABASE_REPLICA_MAX_CONN_IDLE_TIME",
		maxConnLifetimeEnv:       "DATABASE_REPLICA_MAX_CONN_LIFETIME",
		maxConnLifetimeJitterEnv: "DATABASE_REPLICA_MAX_CONN_LIFETIME_JITTER",
		defaultMaxConns:          defaultReplicaMaxConns,
		defaultMinConns:          defaultReplicaMinConns,
		defaultMaxConnLifetime:   defaultReplicaMaxConnLifetime,
		allowZeroMin:             true,
		requireReadOnly:          true,
	}
)

// newDBPool builds a pgxpool with sane production defaults and env overrides.
//
// pgxpool.New(ctx, url) — used previously — silently picks MaxConns =
// max(4, NumCPU). On our prod pods (small CPU request) that resolved to 4,
// which got fully saturated by the daemon claim/heartbeat traffic and showed
// up as ~900ms acquire waits on every query.
//
// Configuration precedence (highest first):
//  1. DATABASE_MAX_CONNS / DATABASE_MIN_CONNS env vars
//  2. pool_max_conns / pool_min_conns query params on DATABASE_URL
//     (honored natively by pgxpool.ParseConfig)
//  3. The defaults defined here (defaultMaxConns / defaultMinConns)
//
// pgx's own built-in default (max(4, NumCPU)) is intentionally NOT used as a
// fallback — it is the value that caused the prod incident.
func newDBPool(ctx context.Context, dbURL string, connectTimeout time.Duration) (*pgxpool.Pool, error) {
	return newSizedDBPool(ctx, dbURL, connectTimeout, primaryPoolSizing)
}

func newReplicaDBPool(ctx context.Context, dbURL string, connectTimeout time.Duration) (*pgxpool.Pool, error) {
	return newSizedDBPool(ctx, dbURL, connectTimeout, replicaPoolSizing)
}

func newSizedDBPool(ctx context.Context, dbURL string, connectTimeout time.Duration, sizing dbPoolSizing) (*pgxpool.Pool, error) {
	cfg, err := dbstartup.ParsePoolConfig(dbURL, connectTimeout)
	if err != nil {
		return nil, err
	}
	applyPoolSizing(cfg, dbURL, sizing)
	// Lets the request logger and HTTP metrics record a request as 499 when
	// its query failed because the client disconnected.
	cfg.ConnConfig.Tracer = querycancel.Tracer{}
	return pgxpool.NewWithConfig(ctx, cfg)
}

func applyPoolSizing(cfg *pgxpool.Config, dbURL string, sizing dbPoolSizing) {
	urlParams := poolParamsFromURL(dbURL)
	if sizing.requireReadOnly {
		// Standby validation is stricter than read-only validation, so preserve
		// an operator's explicit target_session_attrs=standby. Every other value
		// is replaced with read-only to keep the replica contract fail-closed.
		if !sameValidateConnect(
			cfg.ConnConfig.Config.ValidateConnect,
			pgconn.ValidateConnectTargetSessionAttrsStandby,
		) {
			cfg.ConnConfig.Config.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadOnly
		}
	}
	lifetimeFallback := cfg.MaxConnLifetime
	if sizing.defaultMaxConnLifetime > 0 && !urlParams["pool_max_conn_lifetime"] {
		lifetimeFallback = sizing.defaultMaxConnLifetime
	}
	if sizing.maxConnLifetimeEnv != "" {
		cfg.MaxConnLifetime = envDuration(sizing.maxConnLifetimeEnv, lifetimeFallback)
	} else {
		cfg.MaxConnLifetime = lifetimeFallback
	}

	idleFallback := cfg.MaxConnIdleTime
	if sizing.defaultMaxConnIdleTime > 0 && !urlParams["pool_max_conn_idle_time"] {
		idleFallback = sizing.defaultMaxConnIdleTime
	}
	if sizing.maxConnIdleTimeEnv != "" {
		cfg.MaxConnIdleTime = envDuration(sizing.maxConnIdleTimeEnv, idleFallback)
	} else {
		cfg.MaxConnIdleTime = idleFallback
	}

	jitterFallback := cfg.MaxConnLifetimeJitter
	if sizing.defaultMaxConnJitter > 0 && !urlParams["pool_max_conn_lifetime_jitter"] {
		jitterFallback = sizing.defaultMaxConnJitter
	}
	if sizing.maxConnLifetimeJitterEnv != "" {
		cfg.MaxConnLifetimeJitter = envDuration(sizing.maxConnLifetimeJitterEnv, jitterFallback)
	} else {
		cfg.MaxConnLifetimeJitter = jitterFallback
	}

	if sizing.statementCacheCapacity > 0 && !urlParams["statement_cache_capacity"] {
		cfg.ConnConfig.StatementCacheCapacity = sizing.statementCacheCapacity
	}

	applyPoolJITDefault(cfg)

	// Compute the non-env fallback first: honor URL pool_* params if the
	// operator set them, otherwise use our code default. This fallback is
	// also what an *invalid* env value falls back to — never pgx's built-in
	// default of 4/0, which is the value that caused the prod incident.
	maxFallback := sizing.defaultMaxConns
	if urlParams["pool_max_conns"] {
		maxFallback = cfg.MaxConns
	}
	cfg.MaxConns = envInt32(sizing.maxConnsEnv, maxFallback)

	minFallback := sizing.defaultMinConns
	if urlParams["pool_min_conns"] {
		minFallback = cfg.MinConns
	}
	if sizing.allowZeroMin {
		cfg.MinConns = envNonNegativeInt32(sizing.minConnsEnv, minFallback)
	} else {
		cfg.MinConns = envInt32(sizing.minConnsEnv, minFallback)
	}

	if cfg.MinConns > cfg.MaxConns {
		cfg.MinConns = cfg.MaxConns
	}
}

func sameValidateConnect(got, want pgconn.ValidateConnectFunc) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	// pgx exposes its parsed target_session_attrs choice only as this callback.
	// Comparing the URL would miss PGTARGETSESSIONATTRS and service-file input.
	// Value.Pointer is not a general unique function identity guarantee; use it
	// narrowly for pgx's distinct package-level validator functions.
	return reflect.ValueOf(got).Pointer() == reflect.ValueOf(want).Pointer()
}

// poolParamsFromURL returns the set of pool_* query params present on the
// database URL. Used to detect whether the operator already tuned the pool
// via the connection string, so env-less upgrades don't silently override
// existing configuration.
func poolParamsFromURL(dbURL string) map[string]bool {
	out := map[string]bool{}
	u, err := url.Parse(dbURL)
	if err != nil {
		return out
	}
	for k := range u.Query() {
		out[k] = true
	}
	return out
}

// envInt32 reads an int32 from the named env var. Empty / invalid values fall
// back to def and emit a warn so misconfiguration is visible in startup logs.
func envInt32(name string, def int32) int32 {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || v <= 0 {
		slog.Warn("invalid env var, using default",
			"name", name, "value", raw, "default", def, "error", err)
		return def
	}
	return int32(v)
}

func envNonNegativeInt32(name string, def int32) int32 {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || v < 0 {
		slog.Warn("invalid env var, using default",
			"name", name, "value", raw, "default", def, "error", err)
		return def
	}
	return int32(v)
}

func applyPoolJITDefault(cfg *pgxpool.Config) {
	if cfg.ConnConfig.Config.RuntimeParams == nil {
		cfg.ConnConfig.Config.RuntimeParams = map[string]string{}
	}
	if envJIT, ok := parseEnvJIT(databaseJITEnv); ok {
		cfg.ConnConfig.Config.RuntimeParams["jit"] = envJIT
		return
	}
	if hasExplicitJIT(cfg.ConnConfig.Config.RuntimeParams) {
		return
	}
	cfg.ConnConfig.Config.RuntimeParams["jit"] = "off"
}

func hasExplicitJIT(params map[string]string) bool {
	if strings.TrimSpace(params["jit"]) != "" {
		return true
	}
	if opts := params["options"]; opts != "" && jitOptionPattern.MatchString(opts) {
		return true
	}
	return false
}

func parseEnvJIT(name string) (string, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return "", false
	}
	switch strings.ToLower(raw) {
	case "on", "true", "1", "yes":
		return "on", true
	case "off", "false", "0", "no":
		return "off", true
	default:
		slog.Warn("invalid env var, ignoring", "name", name, "value", raw)
		return "", false
	}
}

// logPoolConfig prints the effective pgxpool configuration once at startup.
// Surfacing this is critical because pgxpool defaults are surprisingly small
// (MaxConns = max(4, NumCPU)) — without seeing the value in the log it's
// easy to mistake pool exhaustion for "the database is slow".
func logPoolConfig(role string, pool *pgxpool.Pool) {
	cfg := pool.Config()
	slog.Info("db pool config",
		"role", role,
		"max_conns", cfg.MaxConns,
		"min_conns", cfg.MinConns,
		"max_conn_lifetime", cfg.MaxConnLifetime.String(),
		"max_conn_lifetime_jitter", cfg.MaxConnLifetimeJitter.String(),
		"max_conn_idle_time", cfg.MaxConnIdleTime.String(),
		"health_check_period", cfg.HealthCheckPeriod.String(),
		"statement_cache_capacity", cfg.ConnConfig.StatementCacheCapacity,
		"jit", cfg.ConnConfig.Config.RuntimeParams["jit"],
	)
}

// runDBStatsLogger samples pool.Stat() periodically. It always emits an INFO
// line so operators can see baseline pressure, and emits a WARN whenever the
// EmptyAcquireCount delta is positive — that's the direct symptom of pool
// exhaustion (a request had to wait because no idle conn was available) and
// the smoking gun we're looking for to confirm the slow /tasks/claim
// hypothesis.
func runDBStatsLogger(ctx context.Context, role string, pool *pgxpool.Pool) {
	ticker := time.NewTicker(dbStatsInterval)
	defer ticker.Stop()

	var (
		lastEmpty      int64
		lastAcquire    int64
		lastAcquireDur time.Duration
		lastCanceled   int64
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		s := pool.Stat()
		emptyDelta := s.EmptyAcquireCount() - lastEmpty
		acquireDelta := s.AcquireCount() - lastAcquire
		acquireDurDelta := s.AcquireDuration() - lastAcquireDur
		canceledDelta := s.CanceledAcquireCount() - lastCanceled

		// Average wait per acquire over the last sampling window. Useful
		// because cumulative AcquireDuration alone hides whether the
		// situation is improving or worsening.
		var avgAcquireMs int64
		if acquireDelta > 0 {
			avgAcquireMs = (acquireDurDelta).Milliseconds() / acquireDelta
		}

		fields := []any{
			"role", role,
			"max_conns", s.MaxConns(),
			"total_conns", s.TotalConns(),
			"acquired_conns", s.AcquiredConns(),
			"idle_conns", s.IdleConns(),
			"constructing_conns", s.ConstructingConns(),
			"acquire_count_delta", acquireDelta,
			"empty_acquire_delta", emptyDelta,
			"canceled_acquire_delta", canceledDelta,
			"avg_acquire_ms", avgAcquireMs,
		}

		if emptyDelta > 0 || canceledDelta > 0 {
			slog.Warn("db pool pressure", fields...)
		} else {
			slog.Info("db pool stats", fields...)
		}

		lastEmpty = s.EmptyAcquireCount()
		lastAcquire = s.AcquireCount()
		lastAcquireDur = s.AcquireDuration()
		lastCanceled = s.CanceledAcquireCount()
	}
}
