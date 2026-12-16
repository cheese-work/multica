package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

func newProfileSetSandboxTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "set-sandbox"}
	addCommonProfileFlags(cmd)
	cmd.Flags().String("mode", "", "")
	return cmd
}

func newProfileShowSandboxTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "show-sandbox"}
	addCommonProfileFlags(cmd)
	cmd.Flags().String("output", "table", "")
	return cmd
}

func newProfileClearSandboxTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "clear-sandbox"}
	addCommonProfileFlags(cmd)
	return cmd
}

func TestRuntimeProfileSandboxCLI_SetShowClearAndHumanLocalGuard(t *testing.T) {
	home := t.TempDir()
	redirectTestHome(t, home)

	// Subcommands must be wired under runtimeProfileCmd without touching create/update flags.
	for _, sub := range []string{"set-sandbox", "show-sandbox", "clear-sandbox"} {
		found, _, err := runtimeProfileCmd.Find([]string{sub})
		if err != nil || found == nil || found.Name() != sub {
			t.Fatalf("runtimeProfileCmd missing %s: found=%v err=%v", sub, found, err)
		}
	}

	// Reject invalid modes (including "off" and empty) before writing config.
	for _, bad := range []string{"", "off", "strict", "root"} {
		cmd := newProfileSetSandboxTestCmd()
		_ = cmd.Flags().Set("mode", bad)
		if err := runRuntimeProfileSetSandbox(cmd, []string{"prof-1"}); err == nil {
			t.Fatalf("expected error for invalid mode %q", bad)
		}
	}

	// Reject empty profile ID.
	badIDCmd := newProfileSetSandboxTestCmd()
	_ = badIDCmd.Flags().Set("mode", "on")
	if err := runRuntimeProfileSetSandbox(badIDCmd, []string{"  "}); err == nil {
		t.Fatal("expected error for blank profile ID")
	}

	// Set audit and on, verifying restart notice and persistence.
	for _, tc := range []struct {
		id, mode string
	}{
		{"prof-codex", "audit"},
		{"prof-claude", "on"},
	} {
		cmd := newProfileSetSandboxTestCmd()
		_ = cmd.Flags().Set("mode", tc.mode)
		out, runErr := captureStdout(t, func() error {
			return runRuntimeProfileSetSandbox(cmd, []string{tc.id})
		})
		if runErr != nil {
			t.Fatalf("set-sandbox %s=%s: %v", tc.id, tc.mode, runErr)
		}
		if !strings.Contains(strings.ToLower(out), "restart") {
			t.Fatalf("expected restart indication in output, got %q", out)
		}
	}

	cfg, err := cli.LoadCLIConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RuntimeProfileSandboxModes["prof-codex"] != "audit" || cfg.RuntimeProfileSandboxModes["prof-claude"] != "on" {
		t.Fatalf("persisted modes = %+v", cfg.RuntimeProfileSandboxModes)
	}

	// show-sandbox JSON output for a specific profile and daemon default.
	t.Setenv("MULTICA_SANDBOX_MODE", "off")
	showCmd := newProfileShowSandboxTestCmd()
	_ = showCmd.Flags().Set("output", "json")
	showOut, showErr := captureStdout(t, func() error {
		return runRuntimeProfileShowSandbox(showCmd, []string{"prof-claude"})
	})
	if showErr != nil {
		t.Fatalf("show-sandbox: %v", showErr)
	}
	var payload struct {
		DaemonDefault string `json:"daemon_default"`
		Profiles      []struct {
			ProfileID      string `json:"profile_id"`
			ConfiguredMode string `json:"configured_mode"`
			EffectiveMode  string `json:"effective_mode"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(showOut), &payload); err != nil {
		t.Fatalf("unmarshal show-sandbox JSON (%q): %v", showOut, err)
	}
	if payload.DaemonDefault != "off" || len(payload.Profiles) != 1 ||
		payload.Profiles[0].ProfileID != "prof-claude" ||
		payload.Profiles[0].ConfiguredMode != "on" ||
		payload.Profiles[0].EffectiveMode != "on" {
		t.Fatalf("unexpected show-sandbox JSON: %+v", payload)
	}

	// clear-sandbox removes the key and indicates restart.
	clearCmd := newProfileClearSandboxTestCmd()
	clearOut, clearErr := captureStdout(t, func() error {
		return runRuntimeProfileClearSandbox(clearCmd, []string{"prof-codex"})
	})
	if clearErr != nil {
		t.Fatalf("clear-sandbox: %v", clearErr)
	}
	if !strings.Contains(strings.ToLower(clearOut), "restart") {
		t.Fatalf("expected restart indication on clear-sandbox, got %q", clearOut)
	}
	cfg, err = cli.LoadCLIConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cfg.RuntimeProfileSandboxModes["prof-codex"]; exists {
		t.Fatalf("prof-codex should be cleared: %+v", cfg.RuntimeProfileSandboxModes)
	}
	if cfg.RuntimeProfileSandboxModes["prof-claude"] != "on" {
		t.Fatalf("prof-claude should remain: %+v", cfg.RuntimeProfileSandboxModes)
	}

	// No task-owned setter: daemon-managed tasks cannot set, show, or clear host policy.
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", filepath.Join(t.TempDir(), "task-multica"))

	taskSetCmd := newProfileSetSandboxTestCmd()
	_ = taskSetCmd.Flags().Set("mode", "audit")
	if err := runRuntimeProfileSetSandbox(taskSetCmd, []string{"prof-claude"}); err == nil || !strings.Contains(err.Error(), "daemon-managed task") {
		t.Fatalf("set-sandbox inside task should fail closed, got %v", err)
	}
	taskClearCmd := newProfileClearSandboxTestCmd()
	if err := runRuntimeProfileClearSandbox(taskClearCmd, []string{"prof-claude"}); err == nil || !strings.Contains(err.Error(), "daemon-managed task") {
		t.Fatalf("clear-sandbox inside task should fail closed, got %v", err)
	}
	taskShowCmd := newProfileShowSandboxTestCmd()
	if err := runRuntimeProfileShowSandbox(taskShowCmd, nil); err == nil || !strings.Contains(err.Error(), "daemon-managed task") {
		t.Fatalf("show-sandbox inside task should fail closed, got %v", err)
	}
	// Owner config must remain untouched; under TaskConfigRoot, read the owner path directly.
	rawOwner, err := os.ReadFile(filepath.Join(home, ".multica", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ownerCfg cli.CLIConfig
	if err := json.Unmarshal(rawOwner, &ownerCfg); err != nil {
		t.Fatal(err)
	}
	if ownerCfg.RuntimeProfileSandboxModes["prof-claude"] != "on" {
		t.Fatalf("task mutated owner config: %+v", ownerCfg.RuntimeProfileSandboxModes)
	}
}

// A config.json sandbox_mode with the wrong JSON type stops the daemon from
// starting, so show-sandbox must say so instead of reporting "off", unless env
// decides the mode.
func TestRuntimeProfileShowSandboxReportsInvalidConfigMode(t *testing.T) {
	redirectTestHome(t, t.TempDir())
	var cfg cli.CLIConfig
	if err := json.Unmarshal([]byte(`{"sandbox_mode":true}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := cli.SaveCLIConfig(cfg); err != nil {
		t.Fatal(err)
	}
	show := func() string {
		t.Helper()
		cmd := newProfileShowSandboxTestCmd()
		_ = cmd.Flags().Set("output", "json")
		out, err := captureStdout(t, func() error { return runRuntimeProfileShowSandbox(cmd, []string{"p"}) })
		if err != nil {
			t.Fatalf("show-sandbox: %v", err)
		}
		var payload struct {
			DaemonDefault string `json:"daemon_default"`
		}
		if err := json.Unmarshal([]byte(out), &payload); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		return payload.DaemonDefault
	}

	t.Setenv("MULTICA_SANDBOX_MODE", "")
	if got := show(); !strings.HasPrefix(got, "invalid (config.json sandbox_mode") {
		t.Fatalf("env absent: daemon_default = %q, want an invalid marker", got)
	}
	t.Setenv("MULTICA_SANDBOX_MODE", "on")
	if got := show(); got != "on" {
		t.Fatalf("valid env override: daemon_default = %q, want on", got)
	}
}
