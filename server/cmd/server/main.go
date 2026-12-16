package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/browserlease"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/database"
	"github.com/multica-ai/multica/server/internal/dbreader"
	"github.com/multica-ai/multica/server/internal/dbstartup"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/integrations/ghstack"
	"github.com/multica-ai/multica/server/internal/integrations/wecom"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/maintenance"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/processhardening"
	"github.com/multica-ai/multica/server/internal/profiling"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/scheduler"
	"github.com/multica-ai/multica/server/internal/secrets"
	"github.com/multica-ai/multica/server/internal/selfhosttelemetry"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/featureflag"
	"github.com/multica-ai/multica/server/pkg/llm"
	"github.com/redis/go-redis/v9"
)

var (
	version = "dev"
	build   = ""
	commit  = "unknown"
)

func newNamedRedisClient(base *redis.UniversalOptions, suffix string) redis.UniversalClient {
	opts := *base
	if envBool("REDIS_DISABLE_CLIENT_NAME", false) {
		opts.ClientName = ""
	} else {
		opts.ClientName = redisClientName(opts.ClientName, suffix)
	}
	return redis.NewUniversalClient(&opts)
}

// newClaimRedisClient is a named client that honours its callers' context
// deadlines.
//
// go-redis discards them by default (Options.ContextTimeoutEnabled): a command
// is bounded by the socket timeout instead, so a caller's deadline reaches the
// wire only as a suggestion. That is the right default for the relay's own
// publish traffic, where nobody is holding a stopwatch, and the wrong one for
// the WeCom claim store, whose callers spend budgets they have promised to
// keep — DedupeStore.ClaimBudget is what sizes the dispatcher's outcome grace,
// and a shutdown drain gives its whole sequence of round trips one DrainBudget.
//
// Hence a dedicated client rather than the flag on the shared relay client:
// setting it there would change the timeout behaviour of every publish that
// runs through it, which is a far wider blast radius than this store needs.
func newClaimRedisClient(base *redis.UniversalOptions, suffix string) redis.UniversalClient {
	opts := *base
	opts.ContextTimeoutEnabled = true
	return newNamedRedisClient(&opts, suffix)
}

func redisClientName(existing, suffix string) string {
	if suffix == "" {
		return existing
	}
	if existing != "" {
		return existing + ":" + suffix
	}
	return "multica-api:" + suffix
}

func closeRedisClient(label string, client redis.UniversalClient) {
	if client == nil {
		return
	}
	if err := client.Close(); err != nil {
		slog.Warn("redis client close failed", "client", label, "error", err)
	}
}

func shardedRelayConfigFromEnv() realtime.ShardedStreamRelayConfig {
	cfg := realtime.DefaultShardedStreamRelayConfig()
	cfg.Shards = envPositiveInt("REALTIME_RELAY_SHARDS", cfg.Shards)
	cfg.StreamMaxLen = envPositiveInt64("REALTIME_RELAY_STREAM_MAXLEN", cfg.StreamMaxLen)
	cfg.ReadCount = envPositiveInt64("REALTIME_RELAY_XREAD_COUNT", cfg.ReadCount)
	cfg.ReadBlock = envDuration("REALTIME_RELAY_XREAD_BLOCK", cfg.ReadBlock)
	cfg.ReplayGrace = envDuration("REALTIME_RELAY_REPLAY_GRACE", cfg.ReplayGrace)
	cfg.TrimHorizon = envDuration("REALTIME_RELAY_TRIM_HORIZON", 2*cfg.ReplayGrace)
	cfg.StreamTTL = envDuration("REALTIME_RELAY_STREAM_TTL", cfg.TrimHorizon+cfg.ReplayGrace)
	cfg.TTLRefreshInterval = envDuration("REALTIME_RELAY_TTL_REFRESH_INTERVAL", cfg.TTLRefreshInterval)
	cfg.MaintenanceInterval = envDuration("REALTIME_RELAY_MAINTENANCE_INTERVAL", cfg.MaintenanceInterval)
	cfg.StreamTTLEnabled = envBool("REALTIME_RELAY_STREAM_TTL_ENABLED", false)
	if err := cfg.Validate(); err != nil {
		slog.Warn("invalid realtime relay retention config; normalizing to safe values", "error", err)
	}
	return cfg.Normalized()
}

func realtimeRelayModeFromEnv() string {
	const defaultMode = "sharded"
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("REALTIME_RELAY_MODE")))
	if raw == "" {
		return defaultMode
	}
	switch raw {
	case "sharded", "dual", "legacy":
		return raw
	default:
		slog.Warn("invalid env var, using default", "name", "REALTIME_RELAY_MODE", "value", raw, "default", defaultMode)
		return defaultMode
	}
}

func validateRealtimeRelayMode(mode string, clusterMode bool) error {
	if clusterMode && mode != "sharded" {
		return fmt.Errorf("REALTIME_RELAY_MODE=%s is incompatible with REDIS_CLUSTER_MODE=true; use sharded mode", mode)
	}
	return nil
}

func envPositiveInt(name string, def int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		slog.Warn("invalid env var, using default", "name", name, "value", raw, "default", def, "error", err)
		return def
	}
	return v
}

func envNonNegativeInt(name string, def int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		slog.Warn("invalid env var, using default", "name", name, "value", raw, "default", def, "error", err)
		return def
	}
	return v
}

// maxLLMRetriesLimit caps MULTICA_LLM_MAX_RETRIES. The ceiling is a latency
// budget, not a taste call: SDK backoff is 0.5s doubling to an 8s cap, so 6
// retries spend ~21s and 10 spend ~48s sleeping before the last attempt. Every
// internal caller of pkg/llm runs under a far tighter deadline (8s for chat
// quick actions, 20s for title generation), so a budget past 5 cannot finish —
// it only converts a retryable upstream failure into a deadline-exceeded one.
const maxLLMRetriesLimit = 5

// parseLLMMaxRetries turns the raw MULTICA_LLM_MAX_RETRIES value into the
// tri-state llm.Config.MaxRetries expects: nil for unset (use the default),
// llm.Retries(0) to disable retries, llm.Retries(N) for a ceiling of N.
//
// Unlike the envFooInt helpers above it returns an error instead of warning and
// falling back to a default. A retry budget silently corrected to something the
// operator did not ask for is the failure this knob exists to remove
// (MUL-6364): a typo'd "3x" or a negative must stop the boot, not quietly
// restore the default and look configured.
func parseLLMMaxRetries(raw string) (*llm.RetryOverride, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("must be an integer, got %q", raw)
	}
	if v > maxLLMRetriesLimit {
		return nil, fmt.Errorf("must be at most %d, got %d", maxLLMRetriesLimit, v)
	}
	// llm.Retries owns the lower bound. It is the boundary that makes a negative
	// budget unrepresentable, and this is the only place the server builds one,
	// so the deployment-specific ceiling above and the type-level floor here
	// cannot disagree.
	override, err := llm.Retries(v)
	if err != nil {
		return nil, fmt.Errorf("must not be negative, got %d (use 0 to disable retries)", v)
	}
	return override, nil
}

// parseLLMDisableThinking turns the raw MULTICA_LLM_DISABLE_THINKING value
// into the bool llm.Config.DisableThinking expects. It follows the
// parseLLMMaxRetries contract: unset is a valid state (the knob stays off),
// and anything that does not read as a deliberate true/false stops the boot
// instead of being coerced — a typo'd "ture" that silently did nothing would
// leave an operator debugging latency the configuration claims to remove.
func parseLLMDisableThinking(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return false, nil
	case "1", "true":
		return true, nil
	case "0", "false":
		return false, nil
	default:
		return false, fmt.Errorf("must be a boolean (true/false or 1/0), got %q", raw)
	}
}

func envPositiveInt64(name string, def int64) int64 {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		slog.Warn("invalid env var, using default", "name", name, "value", raw, "default", def, "error", err)
		return def
	}
	return v
}

func envDuration(name string, def time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v <= 0 {
		slog.Warn("invalid env var, using default", "name", name, "value", raw, "default", def.String(), "error", err)
		return def
	}
	return v
}

func envNonNegativeDuration(name string, def time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v < 0 {
		slog.Warn("invalid env var, using default", "name", name, "value", raw, "default", def.String(), "error", err)
		return def
	}
	return v
}

func holdBeforeShutdown(sig os.Signal, signals <-chan os.Signal, duration time.Duration) {
	if duration <= 0 {
		return
	}
	slog.Info("termination signal received; holding before shutdown",
		"signal", sig.String(),
		"duration", duration.String(),
	)
	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-timer.C:
		slog.Info("shutdown hold complete", "duration", duration.String())
	case interruptSig := <-signals:
		slog.Info("shutdown hold interrupted by signal",
			"signal", interruptSig.String(),
			"configured_duration", duration.String(),
		)
	}
}

// mcpPublicEnabled reports whether the public MCP gateway and its OAuth 2.1
// authorization server are mounted. Default off (CHE-12511).
func mcpPublicEnabled() bool {
	return envBool("MULTICA_MCP_ENABLED", false)
}

func envBool(name string, def bool) bool {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		slog.Warn("invalid env var, using default", "name", name, "value", raw, "default", def, "error", err)
		return def
	}
	return v
}

func backgroundServices(h *handler.Handler) (*service.TaskService, *service.AutopilotService) {
	return h.TaskService, h.AutopilotService
}

// jwtSecretBootError returns a non-nil error when the combination of
// JWT_SECRET and APP_ENV is unsafe to boot with: only explicitly allowlisted
// dev/test environments ("development", "dev", "local", "test") may use an
// empty or publicly-known default secret; every other value (including empty
// or "prod") is treated as production (fail-closed).
func jwtSecretBootError(jwtSecret, appEnv string) error {
	return auth.ValidateJWTSecretForEnv(jwtSecret, appEnv)
}

// secretsKeyBootError refuses a production boot without a usable scoped-secrets
// key (MULTICA_SECRETS_KEY). Outside production a missing or malformed key only
// disables the feature; the router logs that. The text never carries key material.
func secretsKeyBootError(status secrets.KeyStatus, appEnv string) error {
	if !strings.EqualFold(strings.TrimSpace(appEnv), "production") || status == secrets.KeyOK {
		return nil
	}
	msg := "MULTICA_SECRETS_KEY is required: generate one with `openssl rand -base64 32`, set it in the server environment and keep a backup copy"
	if status == secrets.KeyMalformed {
		msg += " (value is not base64 of 32 bytes)"
	}
	return fmt.Errorf("%s", msg)
}

// exitOnSecretsKeyBootError stops the process when secretsKeyBootError rejects
// the environment. main and the subprocess boot test share it.
func exitOnSecretsKeyBootError() {
	_, status, _ := secrets.LoadKeyring(os.Getenv)
	if err := secretsKeyBootError(status, os.Getenv("APP_ENV")); err != nil {
		slog.Error("refusing to start: "+err.Error(), "app_env", os.Getenv("APP_ENV"))
		os.Exit(1)
	}
}

// newMainHTTPServer builds the public HTTP server with the production timeout
// defaults. These values are load-bearing safety settings, not cosmetic tuning,
// so they live in one helper that main() and the config regression test share.
//
// Bound header reads to stop Slowloris; IdleTimeout is looser than the
// metrics/profiling servers' 30s for keep-alive-heavy CLI and daemon clients.
// ReadTimeout and WriteTimeout are deliberately left zero so WebSocket upgrades
// (/ws, /api/daemon/ws) on this listener aren't killed mid-connection.
func newMainHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func main() {
	logger.Init()
	if res, err := processhardening.Apply(os.Getenv); err != nil {
		slog.Error("refusing to start: " + err.Error() + "; set " + processhardening.EnvAllowDump + "=true to skip")
		os.Exit(1)
	} else if res.Skipped {
		slog.Warn("process dump protection disabled by " + processhardening.EnvAllowDump)
	}
	// Read the opt-out before constructing any telemetry dependency. In the
	// disabled case no collector or HTTP client is ever created.
	telemetryConfig := selfhosttelemetry.ConfigFromDoNotTrack(os.Getenv("DO_NOT_TRACK"))
	selfhosttelemetry.LogStartupStatus(slog.Default(), telemetryConfig)
	// Warn about missing configuration
	if err := jwtSecretBootError(os.Getenv("JWT_SECRET"), os.Getenv("APP_ENV")); err != nil {
		slog.Error(
			"refusing to start: "+err.Error()+
				"; generate a strong secret with `openssl rand -hex 32` and set JWT_SECRET (see .env.example)",
			"app_env", os.Getenv("APP_ENV"),
		)
		os.Exit(1)
	}
	exitOnSecretsKeyBootError()
	if os.Getenv("JWT_SECRET") == "" {
		slog.Warn("JWT_SECRET is not set — using insecure dev default (allowed only because APP_ENV is a dev/test environment).", "app_env", os.Getenv("APP_ENV"))
	}
	if os.Getenv("RESEND_API_KEY") == "" && strings.TrimSpace(os.Getenv("SMTP_HOST")) == "" {
		slog.Warn("no email backend configured (RESEND_API_KEY and SMTP_HOST both empty) — verification codes will be printed to the log instead of emailed.")
	}
	if os.Getenv("MULTICA_DEV_VERIFICATION_CODE") != "" {
		if !auth.IsDevEnv(os.Getenv("APP_ENV")) {
			slog.Warn("MULTICA_DEV_VERIFICATION_CODE is set but ignored outside development/local/test environments.", "app_env", os.Getenv("APP_ENV"))
		} else {
			slog.Warn("MULTICA_DEV_VERIFICATION_CODE is enabled. Use it only for local development or private test instances.")
		}
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	shutdownHoldDuration := envNonNegativeDuration("MULTICA_SHUTDOWN_HOLD_DURATION", 0)

	// Feature flags: loaded once at startup from MULTICA_FEATURE_FLAGS_FILE
	// (a YAML rule set) with FF_<KEY> env overrides layered on top.
	// See server/pkg/featureflag for the schema and lifecycle rules.
	//
	// Booting the server without any flag config is intentional: when the
	// env var is unset, every IsEnabled call falls through to the caller's
	// default, so existing code paths are unchanged until someone adds a
	// rule. A misconfigured (malformed / missing) file surfaces as a hard
	// error so operators see misconfig the same way they do for any other
	// MULTICA_*_FILE knob.
	flags, err := featureflag.NewServiceFromEnv(featureflag.WithLogger(slog.Default()))
	if err != nil {
		slog.Error("feature flag configuration failed to load", "error", err)
		os.Exit(1)
	}
	_ = flags // adopted by the router (opts.FeatureFlags) and server-side toggle points; see server/pkg/featureflag

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://multica:multica@localhost:5432/multica?sslmode=disable"
	}

	startupSettings := dbstartup.SettingsFromEnv()
	pool, err := newDBPool(context.Background(), dbURL, startupSettings.ConnectTimeout)
	if err != nil {
		slog.Error("unable to connect to database", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	startupCtx, stopStartup := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	retryOptions := startupSettings.RetryOptions()
	retryOptions.ShouldRetry = dbstartup.IsTransientDatabaseError
	retryOptions.OnRetry = func(event dbstartup.RetryEvent) {
		slog.Warn("database unavailable during server startup; retrying",
			"attempt", event.Attempt,
			"retry_in", event.Delay,
			"error", event.Err,
		)
	}
	if err := dbstartup.Retry(startupCtx, retryOptions, pool.Ping); err != nil {
		stopStartup()
		slog.Error("unable to ping database", "error", err)
		os.Exit(1)
	}
	stopStartup()
	slog.Info("connected to database")
	logPoolConfig("primary", pool)

	// The replica is an optional capacity optimization, never a startup
	// dependency. Invalid configuration preserves primary-only behavior. New
	// replica connections are validated as read-only by the pool configuration,
	// while request-driven fallback and a passive circuit breaker handle runtime
	// failures without background SQL.
	var replicaPool *pgxpool.Pool
	if replicaURL := strings.TrimSpace(os.Getenv("DATABASE_REPLICA_URL")); replicaURL != "" {
		replicaPool, err = newReplicaDBPool(context.Background(), replicaURL, startupSettings.ConnectTimeout)
		if err != nil {
			slog.Warn("database replica configuration is invalid; using primary for reads", "error", err)
			replicaPool = nil
		} else {
			defer replicaPool.Close()
			logPoolConfig("replica", replicaPool)
		}
	}

	bus := events.New()
	hub := realtime.NewHub()
	go hub.Run()
	daemonHub := daemonws.NewHub()
	var daemonWakeup interface {
		service.TaskWakeupNotifier
		handler.RuntimeGoneNotifier
	} = daemonHub
	// Nil unless a Redis relay is running: without one there is only one
	// replica, and it both publishes the completion and holds the socket.
	var wecomRelay WecomRelay
	// Built here rather than in the router because the relay's shard readers
	// start before the router exists, and a deliverer registered after they
	// start would miss the replay window they open with. The registry is a
	// bare map with no dependencies, so it can be minted this early and handed
	// down.
	wecomSenders := wecom.NewSendersRegistry()
	var wecomRelayOutbound *wecom.RelayOutbound

	// MUL-1138: when REDIS_URL is set, route fanout through a Redis relay so
	// multiple API nodes can deliver each other's events. Without it the hub
	// is the sole broadcaster and the server stays single-node (legacy).
	// Runtime local-skill stores and realtime relay traffic use separate Redis
	// clients so blocking stream consumers cannot starve request-path Redis
	// operations. Channel leases are initialized separately below from the same
	// global Redis configuration.
	relayCtx, relayCancel := context.WithCancel(context.Background())
	var broadcaster realtime.Broadcaster = hub
	var storeRedis redis.UniversalClient
	var storeRedisPoolSize int
	var channelLeaseRedis redis.UniversalClient
	var relayWriteRedis redis.UniversalClient
	var wecomClaimRedis redis.UniversalClient
	var relayReadRedis redis.UniversalClient
	var shardedReadRedis redis.UniversalClient
	var legacyReadRedis redis.UniversalClient
	var relay realtime.ManagedRelay
	// stopRelay halts the relay readers and drains the WeCom dispatcher. It is
	// called from the shutdown BODY, before the channel supervisor is torn
	// down — the dispatcher's drain sends over the sockets the supervisor
	// owns, and each supervised connection clears its sender on exit, so a
	// drain that runs after that teardown finds ownsSocket false for every
	// installation and discards everything it was built to save. The defer
	// keeps a second call (idempotent via the Once) for the early-return
	// paths that never reach the body's shutdown sequence.
	var stopRelayOnce sync.Once
	stopRelay := func() {
		stopRelayOnce.Do(func() {
			if relay != nil {
				relay.Stop()
			}
			relayCancel()
			if relay != nil {
				relay.Wait()
			}
			// Join the dispatcher BEFORE its Redis clients go away, or the
			// drain races the teardown it depends on.
			wecomRelayOutbound.Wait()
		})
	}
	defer func() {
		stopRelay()
		closeRedisClient("realtime-read-legacy", legacyReadRedis)
		closeRedisClient("realtime-read-sharded", shardedReadRedis)
		closeRedisClient("realtime-read", relayReadRedis)
		closeRedisClient("wecom-claim", wecomClaimRedis)
		closeRedisClient("realtime-write", relayWriteRedis)
		closeRedisClient("channel-lease", channelLeaseRedis)
		closeRedisClient("store", storeRedis)
	}()
	sharedRedisURL := strings.TrimSpace(os.Getenv("REDIS_URL"))
	redisClusterMode := envBool("REDIS_CLUSTER_MODE", false)
	// Main parses shared options instead of using database.NewRedisClient so it
	// can create separate role-specific pools. Request-path clients must also
	// survive a transient startup outage; relay and lease components own their
	// existing bounded readiness probes and failure policies.
	if sharedRedisURL != "" && envBool("REDIS_DISABLE_CLIENT_NAME", false) {
		slog.Info("redis: CLIENT SETNAME disabled (REDIS_DISABLE_CLIENT_NAME=true) for managed Redis compatibility")
	}
	if sharedRedisURL != "" {
		if opts, err := database.NewRedisOptions(database.RedisConfig{URL: sharedRedisURL, ClusterMode: redisClusterMode}); err != nil {
			slog.Error("invalid REDIS_URL — request-path Redis features disabled", "error", err)
		} else {
			storeRedis = newNamedRedisClient(opts, "store")
			storeRedisPoolSize = opts.PoolSize
		}
	}
	if sharedRedisURL != "" {
		opts, err := database.NewRedisOptions(database.RedisConfig{URL: sharedRedisURL, ClusterMode: redisClusterMode})
		if err != nil {
			slog.Error("invalid REDIS_URL — realtime relay falling back to in-memory hub", "error", err)
		} else {
			relayMode := realtimeRelayModeFromEnv()
			if err := validateRealtimeRelayMode(relayMode, redisClusterMode); err != nil {
				slog.Error("invalid realtime relay configuration", "error", err)
				os.Exit(1)
			}
			relayWriteRedis = newNamedRedisClient(opts, "realtime-write")

			relayConfig := shardedRelayConfigFromEnv()
			switch relayMode {
			case "legacy":
				relayReadRedis = newNamedRedisClient(opts, "realtime-read")
				relay = realtime.NewRedisRelayWithClientsAndConfig(hub, relayWriteRedis, relayReadRedis, relayConfig.RetentionConfig())
				slog.Info("daemon websocket wakeup: Redis fanout disabled in legacy realtime relay mode")
			case "dual":
				shardedReadRedis = newNamedRedisClient(opts, "realtime-read-sharded")
				legacyReadRedis = newNamedRedisClient(opts, "realtime-read-legacy")
				sharded := realtime.NewShardedStreamRelay(hub, relayWriteRedis, shardedReadRedis, relayConfig)
				sharded.SetDaemonRuntimeDeliverer(daemonHub)
				wecomRelay = sharded
				legacy := realtime.NewRedisRelayWithClientsAndConfig(hub, relayWriteRedis, legacyReadRedis, relayConfig.RetentionConfig())
				relay = realtime.NewMirroredRelay(sharded, legacy)
				daemonWakeup = daemonws.NewRelayNotifier(daemonHub, sharded)
			default:
				relayReadRedis = newNamedRedisClient(opts, "realtime-read")
				sharded := realtime.NewShardedStreamRelay(hub, relayWriteRedis, relayReadRedis, relayConfig)
				sharded.SetDaemonRuntimeDeliverer(daemonHub)
				wecomRelay = sharded
				relay = sharded
				daemonWakeup = daemonws.NewRelayNotifier(daemonHub, sharded)
			}
			if wecomRelay != nil {
				// LeaseSettle comes from the supervisor's own knob rather than
				// from a constant here: the re-offer chain exists to outlast a
				// lease move, and how long that takes is the supervisor's poll
				// interval, which a deployment can tune.
				leaseSettle, err := channelLeasePollInterval()
				if err != nil {
					slog.Warn("wecom relay: unreadable lease poll interval, using the dispatcher default",
						"error", err)
					leaseSettle = 0
				}
				wecomClaimRedis = newClaimRedisClient(opts, "wecom-claim")
				wecomRelayOutbound = wecom.NewRelayOutbound(wecomRelay,
					wecom.NewRedisDedupe(wecomClaimRedis, 0, slog.Default()),
					wecom.RelayConfig{
						ReplayGrace: relayConfig.ReplayGrace,
						LeaseSettle: leaseSettle,
					}, slog.Default())
				wecomRelay.SetWecomOutboundDeliverer(wecomRelayOutbound)
				wecomRelayOutbound.Start(relayCtx)
			}
			// Every deliverer is registered by this point. The shard readers
			// open on a replay window, so anything registered after Start
			// silently misses it.
			relay.Start(relayCtx)
			broadcaster = realtime.NewDualWriteBroadcaster(hub, relay)
			slog.Info(
				"realtime: Redis relay enabled",
				"node_id", relay.NodeID(),
				"mode", relayMode,
				"shards", relayConfig.Shards,
				"stream_max_len", relayConfig.StreamMaxLen,
				"replay_grace", relayConfig.ReplayGrace.String(),
				"trim_horizon", relayConfig.TrimHorizon.String(),
				"stream_ttl", relayConfig.StreamTTL.String(),
				"stream_ttl_enabled", relayConfig.StreamTTLEnabled,
				"xread_count", relayConfig.ReadCount,
				"xread_block", relayConfig.ReadBlock.String(),
				"store_pool_size", storeRedisPoolSize,
				"realtime_write_pool_size", opts.PoolSize,
				"realtime_read_pool_size", opts.PoolSize,
			)
		}
	} else {
		slog.Info("realtime: REDIS_URL is unset — using in-memory hub (single-node mode)")
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("CHANNEL_WS_LEASE_BACKEND")), "redis") {
		if sharedRedisURL == "" {
			slog.Error("channel leases: REDIS_URL is unset")
		} else if opts, err := database.NewRedisOptions(database.RedisConfig{URL: sharedRedisURL, ClusterMode: redisClusterMode}); err != nil {
			slog.Error("channel leases: invalid Redis URL; supervisor will fail closed", "error", err)
		} else {
			channelLeaseRedis = newNamedRedisClient(opts, "channel-lease")
		}
	}
	registerListeners(bus, broadcaster, newPrivateProjectAudience(db.New(pool)))

	analyticsClient := analytics.NewFromEnv()
	defer analyticsClient.Close()

	queries := db.New(pool)
	hub.SetAuthorizer(newScopeAuthorizer(queries))
	// Order matters: subscriber listeners must register BEFORE notification listeners.
	// The notification listener queries the subscriber table to determine recipients,
	// so subscribers must be written first within the same synchronous event dispatch.
	registerSubscriberListeners(bus, pool)
	registerActivityListeners(bus, queries)
	issueworkflow.RegisterOrphanedAtRunEndListener(bus, queries)
	registerMachinePauseListeners(bus, queries)
	registerNotificationListeners(bus, pool)
	registerChatReplyNotifications(bus, broadcaster, &membershipChecker{queries: queries})
	registerIssueUnreadListeners(bus, queries)
	inboxTrimmer := inbox.NewTrimmer(queries, bus)
	inboxTrimmer.Subscribe(bus)

	metricsConfig := obsmetrics.ConfigFromEnv()
	var metricsServer *http.Server
	var inboxReadMetrics *obsmetrics.InboxReadMetrics
	var httpMetrics *obsmetrics.HTTPMetrics
	var businessMetrics *obsmetrics.BusinessMetrics
	var channelMediaMetrics *obsmetrics.ChannelMediaReconcilerMetrics
	var channelLeaseMetrics *obsmetrics.ChannelLeaseMetrics
	var wecomMetrics *obsmetrics.WecomMetrics
	var dbRoutingMetrics *obsmetrics.DBRoutingMetrics
	if metricsConfig.Enabled() {
		metricsRegistry := obsmetrics.NewRegistry(obsmetrics.RegistryOptions{
			Pool:        pool,
			ReplicaPool: replicaPool,
			Realtime:    realtime.M,
			DaemonWS:    daemonws.M,
			Version:     version,
			Commit:      commit,
		})
		inboxReadMetrics = metricsRegistry.InboxRead
		httpMetrics = metricsRegistry.HTTP
		businessMetrics = metricsRegistry.Business
		channelMediaMetrics = metricsRegistry.ChannelMedia
		channelLeaseMetrics = metricsRegistry.ChannelLease
		wecomMetrics = metricsRegistry.Wecom
		dbRoutingMetrics = metricsRegistry.DBRouting
		// Forward inbound daemon WS frames into the per-kind counter so
		// dashboards can split heartbeat / unknown / invalid traffic.
		if daemonHub != nil {
			daemonHub.SetMessageKindRecorder(businessMetrics)
		}
		metricsServer = obsmetrics.NewServer(metricsConfig.Addr, metricsRegistry.Gatherer)
		if !obsmetrics.IsLoopbackAddr(metricsConfig.Addr) {
			slog.Warn(
				"metrics listener is not loopback-only; restrict access with private networking, allowlists, or proxy auth",
				"addr", metricsConfig.Addr,
			)
		}
	}
	// Construct the BatchedHeartbeatScheduler before the router so it can
	// be injected into the Handler. The Run goroutine starts below
	// alongside the sweeper, and Stop is called explicitly during graceful
	// shutdown so any pending bumps are flushed before we exit.
	heartbeatScheduler := handler.NewBatchedHeartbeatScheduler(queries, handler.DefaultHeartbeatBatchInterval, daemonWakeup)

	// Validate the LLM retry budget before the router exists: an operator who
	// typed a value we cannot honor should see the boot stop, the same way a
	// malformed feature-flag file does above.
	llmMaxRetries, err := parseLLMMaxRetries(os.Getenv("MULTICA_LLM_MAX_RETRIES"))
	if err != nil {
		slog.Error("invalid MULTICA_LLM_MAX_RETRIES", "error", err)
		os.Exit(1)
	}
	var readRecorder dbreader.Recorder
	if dbRoutingMetrics != nil {
		readRecorder = dbRoutingMetrics
	}

	// Same contract for the thinking-off hint: an unparseable value must stop
	// the boot rather than read as "disabled" and look configured.
	llmDisableThinking, err := parseLLMDisableThinking(os.Getenv("MULTICA_LLM_DISABLE_THINKING"))
	if err != nil {
		slog.Error("invalid MULTICA_LLM_DISABLE_THINKING", "error", err)
		os.Exit(1)
	}

	accessAllowlist, err := auth.ParseAccessAllowlist(os.Getenv("ACCESS_ALLOWED_EMAILS"), accessAllowlistEmailLookup(queries))
	if err != nil {
		slog.Error("invalid ACCESS_ALLOWED_EMAILS", "error", err)
		os.Exit(1)
	}
	auth.SetAccessAllowlist(accessAllowlist)

	agentSecrets, err := loadAgentSecrets(context.Background(), queries)
	if err != nil {
		slog.Error("refusing to start: " + err.Error() + "; see docs/agent-secret-encryption.md")
		os.Exit(1)
	}

	// Every credential check refuses a deleted account (MUL-10578). Set
	// before the router starts serving, like the access allowlist above.
	auth.SetAccountStates(auth.NewAccountStates(storeRedis, accountDeletedLookup(queries)))

	r, h := NewRouterWithOptions(pool, hub, bus, analyticsClient, storeRedis, RouterOptions{
		AgentSecrets:        agentSecrets,
		InboxReadMetrics:    inboxReadMetrics,
		HTTPMetrics:         httpMetrics,
		BusinessMetrics:     businessMetrics,
		ChannelLeaseMetrics: channelLeaseMetrics,
		ChannelLeaseRedis:   channelLeaseRedis,
		WecomMetrics:        wecomMetrics,
		DaemonHub:           daemonHub,
		DaemonWakeup:        daemonWakeup,
		WecomSenders:        wecomSenders,
		WecomRelayOutbound:  wecomRelayOutbound,
		FeatureFlags:        flags,
		HeartbeatScheduler:  heartbeatScheduler,
		LLMMaxRetries:       llmMaxRetries,
		LLMDisableThinking:  llmDisableThinking,
	})
	// member_delegation_day exists only for self-host telemetry; DO_NOT_TRACK
	// stops writing it as well as sending the snapshot.
	h.TaskService.RecordMemberActivity = telemetryConfig.Enabled
	// One server_deploy row per new commit (CHE-5709, D14). Display data only:
	// a failed write is logged and never stops the boot.
	deployVersion, _, deployCommit := normalizeServerBuildInfo(version, build, commit)
	if _, err := h.RecordServerDeploy(context.Background(), deployCommit, deployVersion); err != nil {
		slog.Warn("record server deploy failed", "error", err)
	}
	h.InboxTrimmer = inboxTrimmer
	// A nil *pgxpool.Pool must reach the selector as an untyped nil, which is
	// how it knows no replica is configured.
	var replica dbreader.ReplicaPool
	if replicaPool != nil {
		replica = replicaPool
	}
	// Reuse the handler's primary Queries handle so replica routing does not
	// create a second wrapper around the same primary pool.
	h.ReadSelector = dbreader.New(h.Queries, replica, readRecorder)
	h.PRRefresh.SetReadSelector(h.ReadSelector)
	h.TaskService.ReadSelector = h.ReadSelector

	// Reconciled race recoveries in the batched scheduler reuse the same
	// daemon:register refresh the sync transition path publishes. Wired before
	// the scheduler's Run goroutine starts so the field write is race-free.
	heartbeatScheduler.RecoveryNotifier = h

	srv := newMainHTTPServer(":"+port, r)
	collabCallbackServer := newCollabCallbackServer(h, os.Getenv("COLLAB_CALLBACK_ADDR"))
	profilingServer := profiling.NewServer()
	maintenanceServer, maintenanceErr := maintenance.NewServer(os.Getenv("MAINTENANCE_PORT"), maintenance.NewService(pool, maintenance.StatusCategory{}))
	if maintenanceErr != nil {
		slog.Error("maintenance listener disabled", "error", maintenanceErr)
	}
	// CHE-4746: gateway-facing control-plane routes live on this second listener only.
	internalServer, internalErr := newInternalServer(port, internalMounts(h)...)
	if internalErr != nil {
		slog.Error("internal listener disabled", "error", internalErr)
	}

	// Start background workers.
	sweepCtx, sweepCancel := context.WithCancel(context.Background())
	autopilotCtx, autopilotCancel := context.WithCancel(context.Background())
	telemetryWorker := selfhosttelemetry.New(pool, version, telemetryConfig, slog.Default())
	// Reuse the router's services here. In particular, the router wires the
	// EmptyClaim cache into TaskService; constructing a second TaskService for
	// scheduled Autopilot dispatch would send the daemon wakeup without bumping
	// that cache's version, so an idle runtime could keep returning an empty
	// claim until the cache TTL expires.
	taskSvc, autopilotSvc := backgroundServices(h)
	registerAutopilotListeners(bus, autopilotSvc)
	// A pending workflow switch applies when its issue's last live task ends (CHE-7669).
	h.RegisterDeferredWorkflowSwitch(bus)
	// Held WIP-cap runs wake when an issue leaves in_progress (CHE-12093).
	h.RegisterWIPCapRelease(bus)
	// A chained run that failed gets one retry, then blocks the issue (CHE-7675). After the switch: a pending switch wins.
	h.RegisterChainedRunRetry(bus)
	// A task's Steel browser leases end with the task (CHE-4734).
	(&browserlease.Revoker{Queries: queries, Bus: bus, Pool: pool, Audit: handler.BrowserLeaseAudit}).Register()

	// Construct a LivenessStore that mirrors the one wired into the HTTP
	// handler. Both the heartbeat write path (handler) and the sweeper read
	// path (here) must agree on the same Redis-or-Noop choice; if they
	// disagree, online runtimes get falsely marked offline.
	var liveness handler.LivenessStore = handler.NewNoopLivenessStore()
	if storeRedis != nil {
		liveness = handler.NewRedisLivenessStore(storeRedis)
	}

	// Start background sweeper to mark stale runtimes as offline.
	runtimeReconnectGrace := envDuration("MULTICA_RUNTIME_RECONNECT_GRACE", defaultRuntimeReconnectGrace)
	if runtimeReconnectGrace < minimumRuntimeReconnectGrace {
		slog.Warn("runtime reconnect grace is shorter than heartbeat freshness; clamping",
			"configured", runtimeReconnectGrace,
			"minimum", minimumRuntimeReconnectGrace,
		)
		runtimeReconnectGrace = minimumRuntimeReconnectGrace
	}
	// Queued work now expires on the same runtime-liveness signal as in-flight
	// work, so there is no separate queue TTL to tune: a busy runtime keeps its
	// backlog, and a departed one retires everything it owned at once.
	go h.RunQoderConnections(sweepCtx, pool, "http://localhost:"+port)
	go runRuntimeSweeper(sweepCtx, queries, liveness, taskSvc, bus, runtimeReconnectGrace)
	if telemetryWorker != nil {
		go telemetryWorker.Run(sweepCtx)
	}
	// Claim poll histogram -> claim_poll_stats once a minute (CHE-8749 S7a).
	go service.RunClaimPollStatsFlusher(sweepCtx, taskSvc.PollStats, queries)
	go runBackgroundDeadlineSweeper(sweepCtx, taskSvc)
	go runProviderReleaseController(sweepCtx, taskSvc)
	// Heartbeat + silence alert for the read-only provider probe (CHE-4576);
	// off when MULTICA_PROVIDER_RECOVERY_BASE_URL is unset. Webhook alerts, the
	// external heartbeat and the probe credential are opt-in via MULTICA_PROVIDER_*
	// env (CHE-4580).
	if taskSvc.ProviderFailureProbe != nil {
		service.StartProviderProbeMonitor(sweepCtx, os.Getenv, taskSvc.ProviderFailureProbe)
	}
	// Seven-day runtime retention does not share the 30-second liveness tick:
	// its bounded transactions run independently once per hour, so a slow GC
	// round cannot delay offline detection or task recovery.
	go runRuntimeGCSweeper(sweepCtx, pool, queries, taskSvc.Metrics, h)
	// Source-context cleanup is object-store work, so it gets its own goroutine
	// instead of a slot in the runtime sweep tick.
	go runSourceContextSweeper(sweepCtx, taskSvc)
	go runWebhookNonceSweeper(sweepCtx, queries)
	go runGateEvaluationSweeper(sweepCtx, queries)
	go h.RunElevationFenceSweeper(sweepCtx)
	go h.RunRunBudgetHookSweeper(sweepCtx)
	go h.RunSteerReplaySweeper(sweepCtx)
	go inboxTrimmer.Run(sweepCtx)
	go runEnvironmentLogSweeper(sweepCtx, queries)
	go runCommentIdempotencySweeper(sweepCtx, queries)
	if h.ConnectedApps != nil {
		go h.ConnectedApps.RunSweeper(sweepCtx)
	}
	go h.RunHandoffIntentSweeper(sweepCtx)
	go h.RunGitHubRateResumeSweeper(sweepCtx)
	go h.RunLivenessReconciler(sweepCtx)
	go heartbeatScheduler.Run(sweepCtx)
	go runAutopilotFailureMonitor(autopilotCtx, queries, bus, envFailureMonitorConfig())
	if autopilotSvc.QuotaEnabled() {
		go runAutopilotQuotaReconciler(autopilotCtx, autopilotSvc)
	}
	go runDBStatsLogger(sweepCtx, "primary", pool)
	if replicaPool != nil {
		go runDBStatsLogger(sweepCtx, "replica", replicaPool)
	}
	if h.WebhookDeliveryWorker != nil {
		go h.WebhookDeliveryWorker.Run(sweepCtx)
	}
	if h.DecisionWorker != nil {
		go h.DecisionWorker.Run(sweepCtx)
	}
	pushWorker := startPushWorker(sweepCtx, pool, queries)
	if h.SeatCapacityWorker != nil {
		go h.SeatCapacityWorker.Run(sweepCtx)
	}
	if h.TelegramOutbound != nil {
		h.TelegramOutbound.Start(sweepCtx)
	}
	// CHE-3418: a malformed GITHUB_ALLOWED_ACCOUNT_IDS must stop startup. It also
	// installs the refresh pipeline's workspace filter, so it runs before the
	// workers start.
	if err := h.ConfigureGitHubAllowlistFromEnv(); err != nil {
		slog.Error("invalid GitHub allowlist", "error", err)
		os.Exit(1)
	}
	// CHE-4116: move settings.routing_agent into background_agents.routing. Idempotent;
	// a failed copy keeps the old key, so startup stops instead of routing from nothing.
	if n, err := h.MigrateRoutingAgentSetting(sweepCtx); err != nil {
		slog.Error("routing agent setting copy failed", "error", err)
		os.Exit(1)
	} else if n > 0 {
		slog.Info("routing agent setting moved to background_agents.routing", "workspaces", n)
	}
	if h.WeixinOutbound != nil {
		h.WeixinOutbound.Start(sweepCtx)
	}
	if h.WeixinInstall != nil {
		go h.WeixinInstall.RunCleanup(sweepCtx)
	}
	// GitHub PR-card API snapshot pipeline (MUL-5265): worker pool + TTL sweeper.
	// No-op when unconfigured (no App private key).
	// CHE-4143 step 7: stack-link triggers (pull_request webhooks via the
	// handler, and a bounded pass in the 10 min sweep). The mode gate and the
	// GITHUB_STACK_AUTOLINK=0 kill live in the executor; the default mode is report.
	if h.PRRefresh.Enabled() {
		stackStore := ghstack.NewStore(pool)
		stackLinker := &ghstack.Dispatcher{
			Runner:  &ghstack.Executor{API: h.PRRefresh.Client(), Modes: stackStore, Reporter: stackStore},
			Links:   stackStore,
			Backoff: h.PRRefresh,
		}
		stackLinker.Start(sweepCtx)
		h.StackAutolink = stackLinker
		h.PRRefresh.AddSweep(stackLinker.Sweep) // before Start: the sweep loop reads the list
	}
	h.PRRefresh.Start(sweepCtx)
	go h.BackfillGitHubAccountIDs(sweepCtx)
	go h.RunGitHubIntakeWorker(sweepCtx)
	// CHE-2301: relink same-repository PRs the old fork-flag check rejected.
	go func() {
		if _, err := h.RepairUnverifiedHeadPullRequests(sweepCtx); err != nil {
			slog.Warn("github repair: unverified head sweep incomplete", "error", err)
		}
	}()
	go h.RunGitHubIntakeReconciler(sweepCtx)

	// Channel inbound supervisor (MUL-3620): holds the §4.4 WS lease per
	// installation and drives each channel.Channel. It is channel-agnostic,
	// not Lark-specific, but remains nil when lease startup validation fails
	// (notably Redis fail-closed readiness). With no platform registered or no
	// installation rows it simply idles. Lifecycle is bound to sweepCtx so it winds down
	// alongside the other long-running workers, AFTER the HTTP server has
	// drained.
	if h.ChannelSupervisor != nil {
		go h.ChannelSupervisor.Run(sweepCtx)
	}

	if h.LarkTyping != nil {
		go h.LarkTyping.Run(sweepCtx)
	}

	// Deleted workspaces' stored objects; retries what DeleteWorkspace's own
	// pass could not finish.
	if h.WorkspaceObjectPurger != nil {
		go h.WorkspaceObjectPurger.Run(sweepCtx)
	}

	// Media intent-ledger reconciler (PR #5580): settles uploaded-but-unbound
	// channel media objects. An independent worker so object-storage latency
	// spikes cannot starve any other sweeper's cadence.
	if h.ChannelMediaReconciler != nil {
		h.ChannelMediaReconciler.Metrics = channelMediaMetrics
		go h.ChannelMediaReconciler.Run(sweepCtx)
	}

	// WeCom scan-code install worker: drives QR generate + poll out of band, so
	// no HTTP request waits on WeCom. Started even when the scan flow is
	// unconfigured, so any session already in flight reaches a terminal state
	// instead of spinning forever in the admin's dialog.
	if h.WecomInstallWorker != nil {
		go h.WecomInstallWorker.Run(sweepCtx)
	}

	// MUL-2957: DB-backed execution scheduler. The scheduler turns the
	// `sys_cron_executions` table into the distributed lease + audit
	// log for internal periodic jobs. The first job is
	// `rollup_task_usage_hourly`, which replaces the previously
	// operator-registered `pg_cron` entry (still safe to run
	// concurrently — the SQL function holds advisory lock 4246).
	//
	// A failure to register the job is treated as fatal here only at
	// the registration step (a duplicate name is the only realistic
	// cause and indicates a code bug). Once running, the manager
	// surfaces transient errors — DB unreachable, sys_cron_executions
	// missing because of an unusual partial-migration state — by
	// logging them on the tick that fails and retrying on the next
	// cycle, so a temporary outage does not crash the server.
	// TickInterval 10 s: the ops snapshot sampler runs a 30 s plan, and a tick
	// every 30 s lets jitter skip a plan (CHE-2586 L1). Other jobs only pay a
	// cheap due-plan check per tick.
	schedulerMgr := scheduler.NewManager(pool, scheduler.Options{TickInterval: 10 * time.Second})
	if err := schedulerMgr.Register(scheduler.TaskUsageHourlyJob(pool)); err != nil {
		slog.Warn("scheduler: failed to register task_usage_hourly rollup job", "error", err)
	}
	// MUL-3551: scheduled-Autopilot dispatch runs on the same DB-backed
	// scheduler. The job owns its plan_times via PlansForScope (each
	// trigger has its own cron expression, so the Cadence planner does
	// not fit). Crash recovery, occurrence-level idempotency, lease
	// theft, and retry are all reused from the manager + sys_cron_executions
	// — there is no separate goroutine for scheduled Autopilot anymore.
	if err := schedulerMgr.Register(scheduler.SearchIndexChangePruneJob(queries)); err != nil {
		slog.Warn("scheduler: failed to register search index change prune job", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.MCPCallLogPruneJob(queries)); err != nil {
		slog.Warn("scheduler: failed to register mcp call log prune job", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.IssueWakeupJob(&service.IssueWakeupService{Tasks: taskSvc})); err != nil {
		slog.Error("scheduler: register issue wakeups", "error", err)
	}
	// CHE-5121: shared, bounded refresh of the merge pause variables. Without
	// the GitHub App the reader stays nil, the job is a no-op and the pause
	// state stays unknown, which holds every merge_eligibility dispatch.
	pauseVars := &service.IssueWakeupService{Tasks: taskSvc}
	// CHE-12230: share the handler's client so these reads use its ETag cache,
	// single-flight and write-headroom floor, and count in its quota meter.
	if h.PRRefresh.Enabled() {
		pauseVars.PauseVars = h.PRRefresh.Client()
	}
	if err := schedulerMgr.Register(scheduler.MergePauseRefreshJob(pauseVars)); err != nil {
		slog.Error("scheduler: register merge pause refresh", "error", err)
	}
	// CHE-1082: the legacy backfill that opens scoped wakeup definition writes.
	// It runs from the deploy that ships it, so activation needs no manual step.
	if err := schedulerMgr.Register(scheduler.WakeupDefinitionActivationJob(&service.IssueWakeupService{Tasks: taskSvc})); err != nil {
		slog.Error("scheduler: register wakeup definition activation", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.ChatWakeupJob(&service.ChatWakeupService{Tasks: taskSvc})); err != nil {
		slog.Error("scheduler: register chat wakeups", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.StageQueueReleaseJob(taskSvc)); err != nil {
		slog.Error("scheduler: register stage queue release", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.AdmissionDeferralReleaseJob(taskSvc)); err != nil {
		slog.Error("scheduler: register admission deferral release", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.ChildEventSweepJob(&service.IssueWakeupService{Tasks: taskSvc})); err != nil {
		slog.Error("scheduler: register child-done sweep", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.DMProgressDispatchJob(&service.DMProgressDispatcher{Pool: pool, Queries: queries, Bus: bus, DeliverCards: dmProgressDeliveryEnabled()})); err != nil {
		slog.Error("scheduler: register dm progress dispatch", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.IdleStartedGuardJob(h)); err != nil {
		slog.Error("scheduler: register idle started guard", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.IncidentResponseJob(h)); err != nil {
		slog.Error("scheduler: register incident response", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.BlockedEntryLinkSweepJob(h)); err != nil {
		slog.Error("scheduler: register blocked entry link sweep", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.MemberOwnedSweepJob(h)); err != nil {
		slog.Error("scheduler: register member-owned issue sweep", "error", err)
	}
	// CHE-5708: scheduled daemon update cycles fire per machine and drain on a
	// 30 s driver. The ready_to_update hook (UpdateCycleReady) lands with child 9.
	if err := schedulerMgr.Register(scheduler.DaemonUpdateFireJob(pool, queries, h)); err != nil {
		slog.Error("scheduler: register daemon update fire", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.DaemonUpdateCyclesJob(h)); err != nil {
		slog.Error("scheduler: register daemon update cycles", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.ChatWakeupJob(&service.ChatWakeupService{Tasks: taskSvc})); err != nil {
		slog.Error("scheduler: register chat wakeups", "error", err)
	}
	if err := schedulerMgr.Register(scheduler.AutopilotScheduleDispatchJob(pool, queries, autopilotSvc)); err != nil {
		slog.Warn("scheduler: failed to register autopilot_schedule_dispatch job", "error", err)
	}
	// Manifest-declared Plugin schedules share the same durable lease and retry
	// machinery. The job is inert while plugins_v1 is disabled.
	if err := schedulerMgr.Register(scheduler.PluginHookScheduleDispatchJob(queries, h.PluginService)); err != nil {
		slog.Warn("scheduler: failed to register plugin_hook_schedule_dispatch job", "error", err)
	}
	// CHE-766: scheduled deletion of provenance_export_log rows once they pass
	// each workspace's own export_manifest_retention_days (default 90), read
	// live at deletion time with a workspace-scoped receipt per sweep.
	if err := schedulerMgr.Register(scheduler.ProvenanceExportRetentionJob(queries, pool)); err != nil {
		slog.Warn("scheduler: failed to register provenance_export_retention job", "error", err)
	}
	// CHE-2147: the workflow run/job mirror behind the github_run wakeup
	// condition is a 30-day cache; drop rows with no event for that long.
	if err := schedulerMgr.Register(scheduler.GitHubWorkflowRetentionJob(queries)); err != nil {
		slog.Warn("scheduler: failed to register github_workflow_retention job", "error", err)
	}
	// CHE-4937: settle stored release receipts GitHub will not redeliver.
	if err := schedulerMgr.Register(scheduler.ReleaseReceiptSweepJob(h)); err != nil {
		slog.Warn("scheduler: failed to register github_release_receipt_sweep job", "error", err)
	}
	// CHE-2586 L1: ops page snapshots (30 s sampler, 5 min rollup, retention).
	for _, job := range []scheduler.JobSpec{
		scheduler.OpsSnapshotSamplerJob(queries),
		scheduler.OpsSnapshotRollupJob(queries),
		scheduler.OpsRetentionJob(queries),
		scheduler.HostSampleRollupJob(queries),
	} {
		if err := schedulerMgr.Register(job); err != nil {
			slog.Warn("scheduler: failed to register ops job", "job", job.Name, "error", err)
		}
	}
	// MUL-10578: finishes account deletions — leaving or deleting the
	// account's workspaces and removing its personal data — and retries any
	// the deletion request's own pass did not finish.
	if err := schedulerMgr.Register(scheduler.AccountDeletionCleanupJob(func(ctx context.Context) int {
		return h.RunAccountDeletionCleanup(ctx, pgtype.UUID{})
	})); err != nil {
		slog.Error("scheduler: register account deletion cleanup", "error", err)
	}
	// MUL-10967: settles agent turns that ended without a completion event or
	// passed the max-silence window; one replica per bucket.
	if err := schedulerMgr.Register(scheduler.IssueNotifySweepJob(func(ctx context.Context) (int, error) {
		return sweepPendingIssueNotifications(ctx, pool, queries, h.ReadSelector, bus, time.Now())
	})); err != nil {
		slog.Error("scheduler: register issue notify sweep", "error", err)
	}
	// MUL-11202: replays delegated-failure recovery signals; the candidate scan
	// reads every unsettled signal, so one replica runs each bucket.
	if err := schedulerMgr.Register(scheduler.DelegatedFailureRecoveryJob(func(ctx context.Context) (int, error) {
		return sweepPendingDelegatedFailureRecoveries(ctx, taskSvc)
	})); err != nil {
		slog.Error("scheduler: register delegated failure recovery", "error", err)
	}
	go func() {
		_ = schedulerMgr.Run(sweepCtx)
	}()
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	// Every replica polls the data key table so a key added by the key
	// service is used for new writes without a restart. A replica started
	// without the KMS configuration watches the table instead and shuts down
	// once a key appears; the restart then refuses to start.
	if agentSecrets != nil {
		go agentSecrets.Run(sweepCtx)
	} else {
		go watchForDataKeys(sweepCtx, queries, dataKeyWatchInterval, func() {
			select {
			case quit <- syscall.SIGTERM:
			default:
			}
		})
	}

	if metricsServer != nil {
		go func() {
			slog.Info("metrics server starting", "addr", metricsConfig.Addr)
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("metrics server disabled after startup error", "error", err)
			}
		}()
	}

	if maintenanceServer != nil {
		go func() {
			slog.Info("maintenance server starting", "addr", maintenanceServer.Addr)
			if err := maintenanceServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("maintenance listener disabled", "error", err)
			}
		}()
	}

	if internalServer != nil {
		go func() {
			slog.Info("internal listener starting", "addr", internalServer.Addr)
			if err := internalServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("internal listener disabled", "error", err)
			}
		}()
	}

	go func() {
		slog.Info("pprof server starting", "addr", profilingServer.Addr)
		if err := profilingServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("pprof server disabled after startup error", "error", err)
		}
	}()

	if collabCallbackServer != nil {
		go func() {
			slog.Info("collab callback server starting", "addr", collabCallbackServer.Addr)
			if err := collabCallbackServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				// Live editing cannot load or save without it. The API keeps
				// serving, and editors fall back to saving through it.
				slog.Error("collab callback server disabled after startup error", "error", err)
			}
		}()
	}

	go func() {
		slog.Info("server starting", "port", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	sig := <-quit
	holdBeforeShutdown(sig, quit, shutdownHoldDuration)
	// Restore the default behavior so another signal during graceful shutdown
	// can still terminate the process instead of being left unread in quit.
	signal.Stop(quit)

	slog.Info("shutting down server")

	// The order below is the contract, and shutdown.go is where it is stated
	// and pinned. The one that is not self-evident: the WeCom dispatcher must
	// be drained BEFORE sweepCancel, not merely before the supervisor is
	// joined — cancelling the sweeper context is already what makes every
	// supervised connection clear its sender, and a drain past that point
	// finds no socket to deliver over.
	shutdownSequence{
		StopAutopilot: autopilotCancel,
		DrainMaintenance: func() {
			if maintenanceServer == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
			defer cancel()
			if err := maintenanceServer.Shutdown(ctx); err != nil {
				slog.Error("maintenance shutdown interrupted", "error", err)
				_ = maintenanceServer.Close()
			}
		},
		DrainInternal: func() {
			if internalServer == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := internalServer.Shutdown(ctx); err != nil {
				slog.Error("internal listener shutdown interrupted", "error", err)
				_ = internalServer.Close()
			}
		},
		DrainHTTP: func() {
			apiShutdownCtx, apiShutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := srv.Shutdown(apiShutdownCtx); err != nil {
				apiShutdownCancel()
				slog.Error("server forced to shutdown", "error", err)
				os.Exit(1)
			}
			apiShutdownCancel()
			if collabCallbackServer != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := collabCallbackServer.Shutdown(ctx); err != nil {
					slog.Error("collab callback server forced to shutdown", "error", err)
				}
				cancel()
			}
		},
		StopOutboundRelay: stopRelay,
		CancelWorkers:     sweepCancel,
		StopHeartbeats:    heartbeatScheduler.Stop,
		JoinWebhookWorker: func() {
			if h.WebhookDeliveryWorker != nil && !h.WebhookDeliveryWorker.WaitWithTimeout(5*time.Second) {
				slog.Warn("webhook delivery worker did not exit within shutdown timeout")
			}
		},
		JoinDecisionWorker: func() {
			if h.DecisionWorker != nil && !h.DecisionWorker.WaitWithTimeout(5*time.Second) {
				slog.Warn("decision worker did not exit within shutdown timeout")
			}
		},
		JoinPushWorker: func() {
			if pushWorker != nil && !pushWorker.WaitWithTimeout(5*time.Second) {
				slog.Warn("push worker did not exit within shutdown timeout")
			}
		},
		JoinTelegram: func() {
			if h.WeixinOutbound != nil && !h.WeixinOutbound.WaitWithTimeout(5*time.Second) {
				slog.Warn("weixin outbound workers did not exit within shutdown timeout")
			}
			if h.TelegramOutbound != nil && !h.TelegramOutbound.WaitWithTimeout(5*time.Second) {
				slog.Warn("telegram outbound workers did not exit within shutdown timeout")
			}
		},
		// Joined so the lease renewer can issue a final release before exit;
		// otherwise the next replica waits out the whole LeaseTTL on the far
		// side of a redeploy. Bounded: a wedged supervisor falls back to the
		// natural expiry rather than holding shutdown open.
		JoinChannelSupervisor: func() {
			if h.ChannelSupervisor == nil {
				return
			}
			if !h.ChannelSupervisor.WaitWithTimeout(h.ChannelSupervisor.ShutdownTimeout()) {
				slog.Warn("channel supervisor: connections did not exit within shutdown timeout; proceeding",
					"timeout", h.ChannelSupervisor.ShutdownTimeout().String(),
				)
			}
		},
		DrainChannelRouter: func() {
			if h.ChannelSupervisor == nil || h.ChannelRouter == nil {
				return
			}
			drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if !h.ChannelRouter.Drain(drainCtx) {
				slog.Warn("channel router: drain deadline reached; deferred media fallback remains durable")
			}
			drainCancel()
		},
		StopMetricsServer: func() {
			if metricsServer == nil {
				return
			}
			metricsShutdownCtx, metricsShutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := metricsServer.Shutdown(metricsShutdownCtx); err != nil {
				slog.Error("metrics server forced to shutdown", "error", err)
			}
			metricsShutdownCancel()
		},
		StopProfiling: func() {
			profilingShutdownCtx, profilingShutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := profilingServer.Shutdown(profilingShutdownCtx); err != nil {
				slog.Error("pprof server forced to shutdown", "error", err)
			}
			profilingShutdownCancel()
		},
	}.run()
	slog.Info("server stopped")
}

// dmProgressDeliveryEnabled is the server switch for posting progress cards to
// DMs (CHE-7568). It is off unless MULTICA_DM_PROGRESS_DELIVERY is "true" or
// "1"; turn it on in the release that ships the web card and its mute controls
// (CHE-3408).
func dmProgressDeliveryEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MULTICA_DM_PROGRESS_DELIVERY"))) {
	case "true", "1":
		return true
	}
	return false
}
