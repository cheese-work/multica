package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
)

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Manage configuration for multica",
	RunE:  runConfigShow,
}

var configShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show current CLI configuration",
	RunE:  runConfigShow,
}

// configSetSupportedKeys is the whitelist consumed by both `config set`'s
// switch and its --help output, so a new key gets validation, error text,
// and documentation in one place. Order matches configShow output.
var configSetSupportedKeys = []string{
	"server_url",
	"app_url",
	"workspace_id",
	"device_name",
	"runtime_name",
	"workspaces_root",
	"max_concurrent_tasks",
	"reserved_chat_slots",
	"daemon_log_max_size_mb",
	"daemon_log_max_backups",
	"daemon_log_max_age_days",
	"poll_interval",
	"ws_claim_poll_interval",
	"heartbeat_interval",
	"log_level",
	"agent_timeout",
	"agent_idle_watchdog",
	"agent_tool_watchdog",
	"codex_semantic_inactivity_timeout",
	"codex_handshake_timeout",
	"disable_auto_update",
	"auto_update_check_interval",
	"disable_auto_reload",
	"disable_tls_mlkem",
	"sandbox_mode",
	"gc_max_bytes",
	"gc_completed_task_ttl",
	"disk_min_free_pct",
}

var configSetCmd = &cobra.Command{
	Use:   "set <key> <value>",
	Short: "Set a CLI configuration value",
	Long: "Supported keys: " +
		"server_url, app_url, workspace_id, " +
		"device_name, runtime_name, workspaces_root, max_concurrent_tasks, reserved_chat_slots, poll_interval, ws_claim_poll_interval, " +
		"daemon_log_max_size_mb, daemon_log_max_backups, daemon_log_max_age_days, " +
		"heartbeat_interval, agent_timeout, agent_idle_watchdog, agent_tool_watchdog, " +
		"codex_semantic_inactivity_timeout, codex_handshake_timeout, " +
		"disable_auto_update, auto_update_check_interval, disable_auto_reload, disable_tls_mlkem, log_level, " +
		"sandbox_mode, gc_max_bytes, gc_completed_task_ttl, disk_min_free_pct.\n\n" +
		"The host-hygiene keys (sandbox_mode: off|audit|on; gc_max_bytes: e.g. 50GiB, 0 disables; " +
		"gc_completed_task_ttl: e.g. 14d, 0 disables; disk_min_free_pct: 1-40, free-space percent that trips the " +
		"disk-pressure breaker) resolve MULTICA_SANDBOX_MODE / MULTICA_GC_MAX_BYTES / MULTICA_GC_COMPLETED_TASK_TTL / " +
		"MULTICA_DISK_MIN_FREE_PCT env > config.json > built-in default; `multica daemon status --output json` " +
		"shows each effective value and its source under `hygiene`.\n\n" +
		"The daemon keys (device_name, runtime_name, workspaces_root, max_concurrent_tasks, reserved_chat_slots, " +
		"poll_interval, ws_claim_poll_interval, heartbeat_interval, agent_timeout, agent_idle_watchdog, agent_tool_watchdog, " +
		"codex_semantic_inactivity_timeout, codex_handshake_timeout, " +
		"disable_auto_update, auto_update_check_interval, disable_auto_reload) mirror their " +
		"--flag / env counterparts and are read by `daemon start` when " +
		"neither the flag nor the env var is set. " +
		"Precedence: --flag > MULTICA_… env > config.json > built-in default. " +
		"The daemon_log_max_size_mb, daemon_log_max_backups, and daemon_log_max_age_days keys " +
		"take positive integers (MB, files, and days). Valid MULTICA_DAEMON_LOG_MAX_* env values " +
		"override them; invalid env values fall back to config.json, then defaults (20 MB, 5 files, 30 days). " +
		"Duration keys take a Go duration (e.g. '10s', '500ms', '1m30s'); " +
		"most keys require a positive value, while agent_timeout, agent_idle_watchdog, " +
		"and agent_tool_watchdog also accept '0s' to disable their limit. " +
		"disable_auto_update and disable_auto_reload take 'true' or 'false' " +
		"(single-direction: setting one to 'true' turns that behavior off, " +
		"'false' clears the override so env/default decides). Pass an empty " +
		"string to clear a persisted " +
		"value (e.g. `config set poll_interval \"\"`). " +
		"disable_tls_mlkem 'true' leaves the post-quantum key share out of TLS handshakes " +
		"for every command and the daemon, including one started at login, for networks " +
		"that drop large TLS handshakes; a GODEBUG that sets tlsmlkem overrides it. " +
		"log_level controls daemon logs (debug, info, warn, error). LOG_LEVEL overrides it.",
	Args: exactArgs(2),
	RunE: runConfigSet,
}

func init() {
	configCmd.AddCommand(configShowCmd)
	configCmd.AddCommand(configSetCmd)
}

func runConfigShow(cmd *cobra.Command, _ []string) error {
	if err := requireTaskLocalConfigRoot(); err != nil {
		return err
	}
	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return err
	}

	path, _ := cli.CLIConfigPathForProfile(profile)
	fmt.Fprintf(os.Stdout, "Config file: %s\n", path)
	if profile != "" {
		fmt.Fprintf(os.Stdout, "Profile:      %s\n", profile)
	}
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "server_url:", valueOrDefault(cfg.ServerURL, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "app_url:", valueOrDefault(cfg.AppURL, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "workspace_id:", valueOrDefault(cfg.WorkspaceID, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "device_name:", valueOrDefault(cfg.DeviceName, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "runtime_name:", valueOrDefault(cfg.RuntimeName, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "workspaces_root:", valueOrDefault(cfg.WorkspacesRoot, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "max_concurrent_tasks:", intOrDefault(cfg.MaxConcurrentTasks, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %d\n", "reserved_chat_slots:", cfg.ReservedChatSlots)
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "daemon_log_max_size_mb:", intOrDefault(cfg.DaemonLogMaxSizeMB, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "daemon_log_max_backups:", intOrDefault(cfg.DaemonLogMaxBackups, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "daemon_log_max_age_days:", intOrDefault(cfg.DaemonLogMaxAgeDays, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "poll_interval:", valueOrDefault(cfg.PollInterval, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "ws_claim_poll_interval:", valueOrDefault(cfg.WSClaimPollInterval, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "heartbeat_interval:", valueOrDefault(cfg.HeartbeatInterval, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "log_level:", valueOrDefault(cfg.LogLevel, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "agent_timeout:", agentTimeoutDisplay(cfg.AgentTimeout))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "agent_idle_watchdog:", valueOrDefault(cfg.AgentIdleWatchdog, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "agent_tool_watchdog:", valueOrDefault(cfg.AgentToolWatchdog, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "codex_semantic_inactivity_timeout:", valueOrDefault(cfg.CodexSemanticInactivityTimeout, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "codex_handshake_timeout:", valueOrDefault(cfg.CodexHandshakeTimeout, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %t\n", "disable_auto_update:", cfg.DisableAutoUpdate)
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "auto_update_check_interval:", valueOrDefault(cfg.AutoUpdateCheckInterval, "(not set)"))
	fmt.Fprintf(os.Stdout, "%-34s %t\n", "disable_auto_reload:", cfg.DisableAutoReload)
	fmt.Fprintf(os.Stdout, "%-34s %t\n", "disable_tls_mlkem:", cfg.DisableTLSMLKEM)
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "sandbox_mode:", hygieneDisplay(cfg.SandboxMode))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "gc_max_bytes:", hygieneDisplay(cfg.GCMaxBytes))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "gc_completed_task_ttl:", hygieneDisplay(cfg.GCCompletedTaskTTL))
	fmt.Fprintf(os.Stdout, "%-34s %s\n", "disk_min_free_pct:", hygieneDisplay(cfg.DiskMinFreePct))
	return nil
}

func runConfigSet(cmd *cobra.Command, args []string) error {
	if err := requireTaskLocalConfigRoot(); err != nil {
		return err
	}
	key, value := args[0], args[1]

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return err
	}

	if err := applyConfigSet(&cfg, key, value); err != nil {
		return err
	}

	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return err
	}

	storedValue := value
	if key == "workspaces_root" {
		storedValue = cfg.WorkspacesRoot
	}
	fmt.Fprintf(os.Stderr, "Set %s = %s\n", key, storedValue)
	return nil
}

// applyConfigSet mutates cfg in place per (key, value). Split out from
// runConfigSet so tests can exercise the validation branches without
// touching disk. Unknown keys and bad values return errors; the caller
// only saves when this returns nil.
//
// Validation rules keep the on-disk config sane at write time so the
// daemon doesn't have to re-check on every start: an empty duration
// string is treated as "clear the field" (parity with `config set
// server_url ""` clearing a URL), a non-parseable duration is rejected
// up front rather than being persisted and re-erroring later.
func applyConfigSet(cfg *cli.CLIConfig, key, value string) error {
	switch key {
	case "server_url":
		cfg.ServerURL = value
	case "daemon_log_max_size_mb":
		return assignDaemonLogInt(&cfg.DaemonLogMaxSizeMB, key, value, maxDaemonLogSizeMB)
	case "daemon_log_max_backups":
		return assignDaemonLogInt(&cfg.DaemonLogMaxBackups, key, value, maxDaemonLogBackups)
	case "daemon_log_max_age_days":
		return assignDaemonLogInt(&cfg.DaemonLogMaxAgeDays, key, value, maxDaemonLogAgeDays)
	case "app_url":
		cfg.AppURL = value
	case "workspace_id":
		cfg.WorkspaceID = value
	case "device_name":
		cfg.DeviceName = value
	case "runtime_name":
		cfg.RuntimeName = value
	case "workspaces_root":
		value = strings.TrimSpace(value)
		if value == "" {
			cfg.WorkspacesRoot = ""
			return nil
		}
		root, err := filepath.Abs(value)
		if err != nil {
			return fmt.Errorf("resolve workspaces_root: %w", err)
		}
		cfg.WorkspacesRoot = root
	case "max_concurrent_tasks":
		if value == "" {
			if err := validateReservedAgainstMax(cfg.ReservedChatSlots, 0); err != nil {
				return err
			}
			cfg.MaxConcurrentTasks = 0
			return nil
		}
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("max_concurrent_tasks must be an integer: %w", err)
		}
		if n < 0 {
			return fmt.Errorf("max_concurrent_tasks must be >= 0 (got %d)", n)
		}
		if err := validateReservedAgainstMax(cfg.ReservedChatSlots, n); err != nil {
			return err
		}
		cfg.MaxConcurrentTasks = n
	case "reserved_chat_slots":
		if value == "" {
			cfg.ReservedChatSlots = 0
			return nil
		}
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("reserved_chat_slots must be an integer: %w", err)
		}
		if err := validateReservedAgainstMax(n, cfg.MaxConcurrentTasks); err != nil {
			return err
		}
		cfg.ReservedChatSlots = n
	case "poll_interval":
		if value == "" {
			cfg.PollInterval = ""
			return nil
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("poll_interval must be a Go duration (e.g. 10s, 500ms): %w", err)
		}
		// Reject zero and negative durations. Persisting "0s" would look
		// configured in `config show` but be silently ignored at daemon
		// start (the resolver only substitutes strictly positive values),
		// which is exactly the trap reported in #3824's review. Empty
		// string is the one and only way to clear a previously persisted
		// value.
		if d <= 0 {
			return fmt.Errorf("poll_interval must be positive (got %s); use `config set poll_interval \"\"` to clear it", d)
		}
		cfg.PollInterval = value
	case "ws_claim_poll_interval":
		if err := assignPositiveDuration(&cfg.WSClaimPollInterval, key, value); err != nil {
			return err
		}
	case "log_level":
		// Accept the same spellings LOG_LEVEL does, stored in canonical form.
		switch level := strings.ToLower(strings.TrimSpace(value)); level {
		case "", "debug", "info", "warn", "error":
			cfg.LogLevel = level
		case "warning":
			cfg.LogLevel = "warn"
		default:
			return fmt.Errorf("log_level must be debug, info, warn, or error (got %q)", value)
		}
	case "heartbeat_interval":
		if err := assignPositiveDuration(&cfg.HeartbeatInterval, key, value); err != nil {
			return err
		}
	case "agent_timeout":
		// agent_timeout accepts "0s" to explicitly disable the
		// wall-clock cap (see cli.CLIConfig.AgentTimeout). Store the raw
		// string via a pointer so we can distinguish "not set" (nil)
		// from "disabled" (non-nil, "0s") and any positive value.
		if value == "" {
			cfg.AgentTimeout = nil
			return nil
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("agent_timeout must be a Go duration (e.g. 10m, 0s to disable): %w", err)
		}
		if d < 0 {
			return fmt.Errorf("agent_timeout must be >= 0 (got %s); use 0s to disable the cap or \"\" to clear the persisted value", d)
		}
		s := value
		cfg.AgentTimeout = &s
	case "agent_idle_watchdog":
		if err := assignNonNegativeDuration(&cfg.AgentIdleWatchdog, key, value); err != nil {
			return err
		}
	case "agent_tool_watchdog":
		if err := assignNonNegativeDuration(&cfg.AgentToolWatchdog, key, value); err != nil {
			return err
		}
	case "codex_semantic_inactivity_timeout":
		if err := assignPositiveDuration(&cfg.CodexSemanticInactivityTimeout, key, value); err != nil {
			return err
		}
	case "codex_handshake_timeout":
		if err := assignPositiveDuration(&cfg.CodexHandshakeTimeout, key, value); err != nil {
			return err
		}
	case "disable_auto_update":
		if err := assignBool(&cfg.DisableAutoUpdate, key, value); err != nil {
			return err
		}
	case "auto_update_check_interval":
		if err := assignPositiveDuration(&cfg.AutoUpdateCheckInterval, key, value); err != nil {
			return err
		}
	case "disable_auto_reload":
		if err := assignBool(&cfg.DisableAutoReload, key, value); err != nil {
			return err
		}
	case "sandbox_mode", "gc_max_bytes", "gc_completed_task_ttl", "disk_min_free_pct":
		norm, err := daemon.ValidateHygieneConfigValue(key, value)
		if err != nil {
			return fmt.Errorf("%w; use `config set %s \"\"` to clear it", err, key)
		}
		var stored *cli.HygieneValue
		if norm != "" {
			stored = cli.HygieneString(norm)
			if key == "disk_min_free_pct" {
				f, _ := strconv.ParseFloat(norm, 64)
				stored = cli.HygieneNumber(f)
			}
		}
		switch key {
		case "sandbox_mode":
			cfg.SandboxMode = stored
		case "gc_max_bytes":
			cfg.GCMaxBytes = stored
		case "gc_completed_task_ttl":
			cfg.GCCompletedTaskTTL = stored
		case "disk_min_free_pct":
			cfg.DiskMinFreePct = stored
		}
	case "disable_tls_mlkem":
		if err := assignBool(&cfg.DisableTLSMLKEM, key, value); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown config key %q (supported: %s)", key, joinKeys(configSetSupportedKeys))
	}
	return nil
}

func assignDaemonLogInt(dst *int, key, value string, max int64) error {
	if value == "" {
		*dst = 0
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || n <= 0 {
		return fmt.Errorf("%s must be a positive integer; use `config set %s \"\"` to clear it", key, key)
	}
	if int64(n) > max {
		return fmt.Errorf("%s must be at most %d", key, max)
	}
	*dst = n
	return nil
}

// assignBool parses value as a strict bool into dst. Shared by the
// disable_* toggles. Empty string clears the field (false).
func assignBool(dst *bool, key, value string) error {
	if value == "" {
		*dst = false
		return nil
	}
	b, err := strconv.ParseBool(value)
	if err != nil {
		return fmt.Errorf("%s must be 'true' or 'false' (got %q)", key, value)
	}
	*dst = b
	return nil
}

// assignPositiveDuration parses value as a strictly-positive Go duration
// and writes the raw string into dst. Not used by agent_timeout,
// agent_idle_watchdog, or agent_tool_watchdog, whose zero values are
// meaningful.
// Empty string clears the field.
func assignPositiveDuration(dst *string, key, value string) error {
	if value == "" {
		*dst = ""
		return nil
	}
	normalized := strings.TrimSpace(value)
	d, err := time.ParseDuration(normalized)
	if err != nil {
		return fmt.Errorf("%s must be a Go duration (e.g. 10s, 500ms): %w", key, err)
	}
	if d <= 0 {
		return fmt.Errorf("%s must be positive (got %s); use `config set %s \"\"` to clear it", key, d, key)
	}
	*dst = normalized
	return nil
}

func assignNonNegativeDuration(dst *string, key, value string) error {
	if value == "" {
		*dst = ""
		return nil
	}
	normalized := strings.TrimSpace(value)
	d, err := time.ParseDuration(normalized)
	if err != nil {
		return fmt.Errorf("%s must be a Go duration (e.g. 15m, 0s): %w", key, err)
	}
	if d < 0 {
		return fmt.Errorf("%s must be >= 0 (got %s); use `config set %s \"\"` to clear it", key, d, key)
	}
	*dst = normalized
	return nil
}

// agentTimeoutDisplay renders the tri-state agent_timeout value for
// `config show`. nil = not persisted (fall through to env/default);
// non-nil "0s" = explicitly disabled; any other non-nil = the persisted
// duration string.
func agentTimeoutDisplay(v *string) string {
	if v == nil {
		return "(not set)"
	}
	if *v == "" {
		return "(not set)"
	}
	if d, err := time.ParseDuration(*v); err == nil && d == 0 {
		return *v + " (disabled)"
	}
	return *v
}

func valueOrDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// validateReservedAgainstMax checks a reservation against the cap the daemon
// will run with at start-up. It resolves the persisted max exactly as
// `multica daemon start` does (the env var, when set, beats the persisted
// value), so a value accepted here is never refused when the daemon starts.
// A --max-concurrent-tasks flag given at start is not known here.
func validateReservedAgainstMax(reserved, persistedMax int) error {
	override := resolveDaemonIntOverride(0, "MULTICA_DAEMON_MAX_CONCURRENT_TASKS", persistedMax)
	max, err := daemon.EffectiveMaxConcurrentTasks(override)
	if err != nil {
		return err
	}
	return daemon.ValidateReservedChatSlots(reserved, max)
}

func intOrDefault(v int, fallback string) string {
	if v == 0 {
		return fallback
	}
	return strconv.Itoa(v)
}

// joinKeys renders the supported-keys list for the error message. Cheap
// to keep tiny rather than pulling in strings.Join through Sprintf tricks.
func joinKeys(keys []string) string {
	out := ""
	for i, k := range keys {
		if i > 0 {
			out += ", "
		}
		out += k
	}
	return out
}

// hygieneDisplay renders a raw config.json hygiene value for `config show`.
func hygieneDisplay(v *cli.HygieneValue) string {
	text, set, err := v.Text()
	switch {
	case err != nil:
		return "(invalid: " + err.Error() + ")"
	case !set:
		return "(not set)"
	}
	return text
}
