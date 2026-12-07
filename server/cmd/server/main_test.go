package main

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/secrets"
	"github.com/redis/go-redis/v9"
)

func TestRedisClientName(t *testing.T) {
	tests := []struct {
		name     string
		existing string
		suffix   string
		want     string
	}{
		{"empty_suffix_returns_existing", "multica-api:store", "", "multica-api:store"},
		{"empty_existing_uses_default_prefix", "", "store", "multica-api:store"},
		{"both_set_joins_with_colon", "custom", "store", "custom:store"},
		{"empty_both_returns_empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redisClientName(tt.existing, tt.suffix)
			if got != tt.want {
				t.Errorf("redisClientName(%q, %q) = %q, want %q", tt.existing, tt.suffix, got, tt.want)
			}
		})
	}
}

func TestValidateRealtimeRelayMode(t *testing.T) {
	tests := []struct {
		name        string
		mode        string
		clusterMode bool
		wantErr     bool
	}{
		{name: "standalone legacy", mode: "legacy"},
		{name: "standalone dual", mode: "dual"},
		{name: "cluster sharded", mode: "sharded", clusterMode: true},
		{name: "cluster legacy", mode: "legacy", clusterMode: true, wantErr: true},
		{name: "cluster dual", mode: "dual", clusterMode: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRealtimeRelayMode(tt.mode, tt.clusterMode)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateRealtimeRelayMode(%q, %t) error = %v, wantErr %t", tt.mode, tt.clusterMode, err, tt.wantErr)
			}
		})
	}
}

func TestShardedRelayConfigFromEnvDerivesSafeRetention(t *testing.T) {
	t.Setenv("REALTIME_RELAY_STREAM_MAXLEN", "")
	t.Setenv("REALTIME_RELAY_REPLAY_GRACE", "20m")
	t.Setenv("REALTIME_RELAY_TRIM_HORIZON", "")
	t.Setenv("REALTIME_RELAY_STREAM_TTL", "")

	cfg := shardedRelayConfigFromEnv()
	if cfg.StreamMaxLen != 2000 {
		t.Fatalf("stream max len = %d, want 2000", cfg.StreamMaxLen)
	}
	if cfg.TrimHorizon != 40*time.Minute {
		t.Fatalf("trim horizon = %s, want 40m", cfg.TrimHorizon)
	}
	if cfg.StreamTTL != 60*time.Minute {
		t.Fatalf("stream TTL = %s, want 60m", cfg.StreamTTL)
	}
	if cfg.StreamTTLEnabled {
		t.Fatal("stream TTL must remain disabled until the staged rollout flag is enabled")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("derived retention config is invalid: %v", err)
	}
}

func TestShardedRelayConfigFromEnvEnablesTTLExplicitly(t *testing.T) {
	t.Setenv("REALTIME_RELAY_STREAM_TTL_ENABLED", "true")

	cfg := shardedRelayConfigFromEnv()
	if !cfg.StreamTTLEnabled {
		t.Fatal("stream TTL flag was not applied")
	}
	retention := cfg.RetentionConfig()
	if !retention.StreamTTLEnabled || retention.StreamTTL != cfg.StreamTTL {
		t.Fatalf("legacy retention config diverged from sharded config: %+v", retention)
	}
}

func TestShardedRelayConfigFromEnvNormalizesUnsafeOverrides(t *testing.T) {
	t.Setenv("REALTIME_RELAY_REPLAY_GRACE", "5m")
	t.Setenv("REALTIME_RELAY_TRIM_HORIZON", "4m")
	t.Setenv("REALTIME_RELAY_STREAM_TTL", "3m")

	cfg := shardedRelayConfigFromEnv()
	if cfg.TrimHorizon != 10*time.Minute {
		t.Fatalf("trim horizon = %s, want 10m", cfg.TrimHorizon)
	}
	if cfg.StreamTTL != 15*time.Minute {
		t.Fatalf("stream TTL = %s, want 15m", cfg.StreamTTL)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("normalized retention config is invalid: %v", err)
	}
}

func TestNewNamedRedisClient_SetsClientName(t *testing.T) {
	t.Setenv("REDIS_DISABLE_CLIENT_NAME", "")
	base := &redis.UniversalOptions{Addrs: []string{"localhost:6379"}}
	client := newNamedRedisClient(base, "store")
	defer client.Close()

	opts := client.(*redis.Client).Options()
	if opts.ClientName != "multica-api:store" {
		t.Errorf("ClientName = %q, want %q", opts.ClientName, "multica-api:store")
	}
}

func TestNewNamedRedisClient_DisableClientName(t *testing.T) {
	t.Setenv("REDIS_DISABLE_CLIENT_NAME", "true")
	base := &redis.UniversalOptions{Addrs: []string{"localhost:6379"}}
	client := newNamedRedisClient(base, "store")
	defer client.Close()

	opts := client.(*redis.Client).Options()
	if opts.ClientName != "" {
		t.Errorf("ClientName = %q, want empty when REDIS_DISABLE_CLIENT_NAME=true", opts.ClientName)
	}
}

func TestNewNamedRedisClient_DisableClientName_ClearsPreExistingName(t *testing.T) {
	t.Setenv("REDIS_DISABLE_CLIENT_NAME", "true")
	// Simulate REDIS_URL with ?client_name=foo — ParseURL sets ClientName.
	base := &redis.UniversalOptions{Addrs: []string{"localhost:6379"}, ClientName: "foo"}
	client := newNamedRedisClient(base, "store")
	defer client.Close()

	opts := client.(*redis.Client).Options()
	if opts.ClientName != "" {
		t.Errorf("ClientName = %q, want empty: REDIS_DISABLE_CLIENT_NAME must clear pre-existing name from URL", opts.ClientName)
	}
}

func TestNewNamedRedisClient_DisableClientName_InvalidValue(t *testing.T) {
	t.Setenv("REDIS_DISABLE_CLIENT_NAME", "not-a-bool")
	base := &redis.UniversalOptions{Addrs: []string{"localhost:6379"}}
	client := newNamedRedisClient(base, "store")
	defer client.Close()

	opts := client.(*redis.Client).Options()
	// Invalid value falls back to default (false), so ClientName IS set
	if opts.ClientName != "multica-api:store" {
		t.Errorf("ClientName = %q, want %q (invalid env should fall back to naming enabled)", opts.ClientName, "multica-api:store")
	}
}

// TestNormalizeServerVersion covers the router-config wiring path (not just
// a hand-set handler.Config field): an unstamped "dev" build must not leak
// into /api/config's server_version, or the Help popover would render
// "Server version dev" instead of hiding the row.
func TestNormalizeServerVersion(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"unstamped_dev_default_becomes_empty", "dev", ""},
		{"already_empty_stays_empty", "", ""},
		{"stamped_release_tag_passes_through", "v0.4.0", "v0.4.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeServerVersion(tt.in); got != tt.want {
				t.Errorf("normalizeServerVersion(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeServerBuildInfo(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		build       string
		commit      string
		wantVersion string
		wantBuild   string
		wantCommit  string
	}{
		{
			name:        "unstamped_dev_omits_all_three",
			version:     "dev",
			build:       "20261021-0856",
			commit:      "1de8883940587ab1234567890abcdef123456789",
			wantVersion: "",
			wantBuild:   "",
			wantCommit:  "",
		},
		{
			name:        "separate_version_build_and_full_commit",
			version:     "0.6.3",
			build:       "20261021-0856",
			commit:      "1de8883940587ab1234567890abcdef123456789",
			wantVersion: "0.6.3",
			wantBuild:   "20261021-0856",
			wantCommit:  "1de8883",
		},
		{
			name:        "upstream_release_without_build_stamp_and_unknown_commit",
			version:     "0.6.3",
			build:       "",
			commit:      "unknown",
			wantVersion: "0.6.3",
			wantBuild:   "",
			wantCommit:  "",
		},
		{
			name:        "combined_version_splits_when_build_arg_empty",
			version:     "0.6.3-20261021-0856",
			build:       "",
			commit:      "1de8883",
			wantVersion: "0.6.3",
			wantBuild:   "20261021-0856",
			wantCommit:  "1de8883",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotVersion, gotBuild, gotCommit := normalizeServerBuildInfo(tt.version, tt.build, tt.commit)
			if gotVersion != tt.wantVersion || gotBuild != tt.wantBuild || gotCommit != tt.wantCommit {
				t.Errorf("normalizeServerBuildInfo(%q, %q, %q) = (%q, %q, %q), want (%q, %q, %q)",
					tt.version, tt.build, tt.commit,
					gotVersion, gotBuild, gotCommit,
					tt.wantVersion, tt.wantBuild, tt.wantCommit)
			}
		})
	}
}

func TestEnvBool(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
		def   bool
		want  bool
	}{
		{"empty_returns_default_false", "TEST_ENV_BOOL_1", "", false, false},
		{"empty_returns_default_true", "TEST_ENV_BOOL_2", "", true, true},
		{"true_string", "TEST_ENV_BOOL_3", "true", false, true},
		{"false_string", "TEST_ENV_BOOL_4", "false", true, false},
		{"one_is_true", "TEST_ENV_BOOL_5", "1", false, true},
		{"zero_is_false", "TEST_ENV_BOOL_6", "0", true, false},
		{"invalid_returns_default", "TEST_ENV_BOOL_7", "maybe", false, false},
		{"invalid_returns_default_true", "TEST_ENV_BOOL_8", "maybe", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value != "" {
				t.Setenv(tt.key, tt.value)
			} else {
				os.Unsetenv(tt.key)
			}
			got := envBool(tt.key, tt.def)
			if got != tt.want {
				t.Errorf("envBool(%q, %v) = %v, want %v", tt.key, tt.def, got, tt.want)
			}
		})
	}
}

func TestEnvNonNegativeDuration(t *testing.T) {
	tests := []struct {
		name  string
		value string
		def   time.Duration
		want  time.Duration
	}{
		{name: "unset returns default", def: 3 * time.Second, want: 3 * time.Second},
		{name: "empty returns default", value: "", def: 2 * time.Second, want: 2 * time.Second},
		{name: "bare zero disables hold", value: "0", def: time.Second, want: 0},
		{name: "zero duration disables hold", value: "0s", def: time.Second, want: 0},
		{name: "positive duration", value: "5m", want: 5 * time.Minute},
		{name: "invalid returns default", value: "later", def: 4 * time.Second, want: 4 * time.Second},
		{name: "negative returns default", value: "-1s", def: 4 * time.Second, want: 4 * time.Second},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := "TEST_NON_NEGATIVE_DURATION_" + strconv.Itoa(i)
			if tt.name == "unset returns default" {
				os.Unsetenv(key)
			} else {
				t.Setenv(key, tt.value)
			}
			if got := envNonNegativeDuration(key, tt.def); got != tt.want {
				t.Fatalf("envNonNegativeDuration(%q, %s) = %s, want %s", key, tt.def, got, tt.want)
			}
		})
	}
}

func TestEnvNonNegativeInt(t *testing.T) {
	tests := []struct {
		name  string
		value string
		def   int
		want  int
	}{
		{name: "unset returns default", def: 10, want: 10},
		{name: "zero disables gate", value: "0", def: 10, want: 0},
		{name: "positive override", value: "25", def: 10, want: 25},
		{name: "invalid returns default", value: "many", def: 10, want: 10},
		{name: "negative returns default", value: "-1", def: 10, want: 10},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := "TEST_NON_NEGATIVE_INT_" + strconv.Itoa(i)
			if tt.name == "unset returns default" {
				os.Unsetenv(key)
			} else {
				t.Setenv(key, tt.value)
			}
			if got := envNonNegativeInt(key, tt.def); got != tt.want {
				t.Fatalf("envNonNegativeInt(%q, %d) = %d, want %d", key, tt.def, got, tt.want)
			}
		})
	}
}

func TestHoldBeforeShutdown(t *testing.T) {
	const hold = 10 * time.Millisecond
	started := time.Now()
	holdBeforeShutdown(syscall.SIGTERM, nil, hold)
	if elapsed := time.Since(started); elapsed < hold {
		t.Fatalf("holdBeforeShutdown returned after %s, before configured hold %s", elapsed, hold)
	}
}

func TestHoldBeforeShutdownInterruptedBySecondSignal(t *testing.T) {
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGINT
	done := make(chan struct{})

	go func() {
		holdBeforeShutdown(syscall.SIGTERM, signals, time.Minute)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("holdBeforeShutdown did not return after a second signal")
	}
	if len(signals) != 0 {
		t.Fatal("holdBeforeShutdown did not consume the second signal")
	}
}

func TestHoldBeforeShutdownDisabled(t *testing.T) {
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGINT
	holdBeforeShutdown(syscall.SIGTERM, signals, 0)
	if len(signals) != 1 {
		t.Fatal("disabled hold should not consume another signal")
	}
}

func TestJWTSecretBootError(t *testing.T) {
	strong := "a1b2c3d4e5f60718293a4b5c6d7e8f9012a3b4c5d6e7f8091a2b3c4d5e6f70819"
	tests := []struct {
		name      string
		jwtSecret string
		appEnv    string
		wantErr   bool
	}{
		{"production_with_empty_secret_is_rejected", "", "production", true},
		{"production_with_code_default_is_rejected", "multica-dev-secret-change-in-production", "production", true},
		{"production_with_compose_default_is_rejected", "change-me-in-production", "production", true},
		{"production_with_uppercase_env_is_rejected", "change-me-in-production", "PRODUCTION", true},
		{"production_with_whitespace_env_is_rejected", "change-me-in-production", " production ", true},
		{"empty_env_with_empty_secret_is_rejected", "", "", true},
		{"empty_env_with_code_default_is_rejected", "multica-dev-secret-change-in-production", "", true},
		{"prod_env_with_empty_secret_is_rejected", "", "prod", true},
		{"prod_env_with_code_default_is_rejected", "multica-dev-secret-change-in-production", "prod", true},
		{"staging_env_with_empty_secret_is_rejected", "", "staging", true},
		{"production_with_strong_secret_is_accepted", strong, "production", false},
		{"empty_env_with_strong_secret_is_accepted", strong, "", false},
		{"prod_env_with_strong_secret_is_accepted", strong, "prod", false},
		{"development_with_empty_secret_is_allowed", "", "development", false},
		{"development_with_weak_secret_is_allowed", "change-me-in-production", "development", false},
		{"dev_with_empty_secret_is_allowed", "", "dev", false},
		{"local_with_empty_secret_is_allowed", "", "local", false},
		{"test_with_empty_secret_is_allowed", "", "test", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := jwtSecretBootError(tt.jwtSecret, tt.appEnv)
			if tt.wantErr && err == nil {
				t.Fatalf("jwtSecretBootError(%q, %q) = nil, want error", tt.jwtSecret, tt.appEnv)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("jwtSecretBootError(%q, %q) = %v, want nil", tt.jwtSecret, tt.appEnv, err)
			}
		})
	}
}

// TestNewMainHTTPServerTimeouts pins the production timeout defaults on the
// public HTTP server. These are safety settings, not tuning: removing them,
// resetting them to zero, or making ReadTimeout/WriteTimeout non-zero would
// silently reintroduce the Slowloris exposure or start killing uploads and
// long-lived WebSocket connections mid-stream — none of which the rest of the
// suite would catch.
func TestNewMainHTTPServerTimeouts(t *testing.T) {
	srv := newMainHTTPServer(":8080", nil)

	if got, want := srv.ReadHeaderTimeout, 5*time.Second; got != want {
		t.Errorf("ReadHeaderTimeout = %v, want %v", got, want)
	}
	if got, want := srv.IdleTimeout, 120*time.Second; got != want {
		t.Errorf("IdleTimeout = %v, want %v", got, want)
	}
	// Zero is intentional: WebSocket upgrades and large uploads share this
	// listener and must not be bounded by a whole-request deadline.
	if got := srv.ReadTimeout; got != 0 {
		t.Errorf("ReadTimeout = %v, want 0", got)
	}
	if got := srv.WriteTimeout; got != 0 {
		t.Errorf("WriteTimeout = %v, want 0", got)
	}
}

func TestSecretsKeyBootError(t *testing.T) {
	tests := []struct {
		name    string
		status  secrets.KeyStatus
		appEnv  string
		wantErr string
	}{
		{"production_unset", secrets.KeyUnset, "production", "openssl rand -base64 32"},
		{"production_malformed", secrets.KeyMalformed, " PRODUCTION ", "not base64 of 32 bytes"},
		{"production_ok", secrets.KeyOK, "production", ""},
		{"development_unset", secrets.KeyUnset, "development", ""},
		{"empty_env_malformed", secrets.KeyMalformed, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := secretsKeyBootError(tt.status, tt.appEnv)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

// TestSecretsKeyBootHelper is the child process of the boot tests below. It
// runs the same exit path main uses and reports "booted" if it returns.
func TestSecretsKeyBootHelper(t *testing.T) {
	if os.Getenv("MULTICA_BOOT_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	exitOnSecretsKeyBootError()
	os.Stdout.WriteString("booted\n")
}

func runBootHelper(t *testing.T, env ...string) (exitCode int, stdout, stderr string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSecretsKeyBootHelper$")
	cmd.Env = append([]string{"MULTICA_BOOT_HELPER=1", "PATH=" + os.Getenv("PATH"), "DATABASE_URL=" + os.Getenv("DATABASE_URL")}, env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		exitCode = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run helper: %v", err)
	}
	return exitCode, out.String(), errb.String()
}

func TestBoot_SecretsKeyRequiredInProduction(t *testing.T) {
	code, _, stderr := runBootHelper(t, "APP_ENV=production")
	if code == 0 || !strings.Contains(stderr, "openssl rand -base64 32") {
		t.Fatalf("exit=%d stderr=%q, want non-zero and the generator hint", code, stderr)
	}
}

func TestBoot_SecretsKeyMalformed(t *testing.T) {
	code, _, stderr := runBootHelper(t, "APP_ENV=production", "MULTICA_SECRETS_KEY=not-base64!")
	if code == 0 || !strings.Contains(stderr, "not base64 of 32 bytes") {
		t.Fatalf("exit=%d stderr=%q, want non-zero and the malformed hint", code, stderr)
	}
	if strings.Contains(stderr, "not-base64!") {
		t.Fatalf("stderr leaks the key value: %q", stderr)
	}
}

func TestBoot_SecretsKeyUnsetInDevelopmentBoots(t *testing.T) {
	code, stdout, stderr := runBootHelper(t, "APP_ENV=development")
	if code != 0 || !strings.Contains(stdout, "booted") {
		t.Fatalf("exit=%d stdout=%q stderr=%q, want a normal boot", code, stdout, stderr)
	}

	var workspaceExists bool
	if err := testPool.QueryRow(context.Background(), `
		SELECT EXISTS (SELECT 1 FROM workspace WHERE id = $1)
	`, testWorkspaceID).Scan(&workspaceExists); err != nil {
		t.Fatalf("check integration workspace after boot helper: %v", err)
	}
	if !workspaceExists {
		t.Fatal("boot helper deleted the integration test workspace")
	}
}

// TestMainCallsSecretsKeyBootCheck proves main() runs the boot check: the
// subprocess tests above exercise the helper, not main, so a deleted call
// would otherwise pass every test.
func TestMainCallsSecretsKeyBootCheck(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	found := false
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "main" || fn.Recv != nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "exitOnSecretsKeyBootError" {
					found = true
				}
			}
			return true
		})
	}
	if !found {
		t.Fatal("main() does not call exitOnSecretsKeyBootError")
	}
}
