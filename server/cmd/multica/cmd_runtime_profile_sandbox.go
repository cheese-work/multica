package main

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

var runtimeProfileSetSandboxCmd = &cobra.Command{
	Use:   "set-sandbox <profile-id>",
	Short: "Set a per-machine sandbox mode override (audit or on) for a runtime profile",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileSetSandbox,
}

var runtimeProfileShowSandboxCmd = &cobra.Command{
	Use:   "show-sandbox [profile-id]",
	Short: "Show per-machine sandbox mode overrides for runtime profiles",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runRuntimeProfileShowSandbox,
}

var runtimeProfileClearSandboxCmd = &cobra.Command{
	Use:   "clear-sandbox <profile-id>",
	Short: "Remove a per-machine sandbox mode override for a runtime profile",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileClearSandbox,
}

func init() {
	runtimeProfileCmd.AddCommand(runtimeProfileSetSandboxCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileShowSandboxCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileClearSandboxCmd)

	runtimeProfileSetSandboxCmd.Flags().String("mode", "", "Sandbox mode override: audit or on (required)")
	runtimeProfileShowSandboxCmd.Flags().String("output", "table", "Output format: table or json")
}

func parseOperatorProfileSandboxMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case "audit", "on":
		return mode, nil
	case "off":
		return "", fmt.Errorf("invalid --mode %q: must be audit or on (use clear-sandbox to fall back to daemon default)", raw)
	default:
		return "", fmt.Errorf("invalid --mode %q: must be audit or on", raw)
	}
}

func runRuntimeProfileSetSandbox(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("runtime profile set-sandbox"); err != nil {
		return err
	}
	profileID := strings.TrimSpace(args[0])
	if profileID == "" {
		return fmt.Errorf("profile ID is required")
	}
	rawMode, _ := cmd.Flags().GetString("mode")
	mode, err := parseOperatorProfileSandboxMode(rawMode)
	if err != nil {
		return err
	}

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return fmt.Errorf("load CLI config: %w", err)
	}
	if cfg.RuntimeProfileSandboxModes == nil {
		cfg.RuntimeProfileSandboxModes = map[string]string{}
	}
	cfg.RuntimeProfileSandboxModes[profileID] = mode
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return fmt.Errorf("save CLI config: %w", err)
	}
	fmt.Printf("Set sandbox mode for runtime profile %s to %s on this machine.\n", profileID, mode)
	fmt.Println("Restart the daemon for the change to take effect.")
	return nil
}

type runtimeProfileSandboxView struct {
	ProfileID      string `json:"profile_id"`
	ConfiguredMode string `json:"configured_mode"`
	EffectiveMode  string `json:"effective_mode"`
}

func runRuntimeProfileShowSandbox(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("runtime profile show-sandbox"); err != nil {
		return err
	}
	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return fmt.Errorf("load CLI config: %w", err)
	}

	// Same precedence the daemon uses: MULTICA_SANDBOX_MODE env, then the
	// profile's config.json sandbox_mode, then off.
	rawDaemonMode := os.Getenv("MULTICA_SANDBOX_MODE")
	var cfgModeErr error
	if strings.TrimSpace(rawDaemonMode) == "" {
		rawDaemonMode, _, cfgModeErr = cfg.SandboxMode.Text()
	}
	daemonDefault := ""
	if cfgModeErr != nil {
		// The daemon refuses to start on this value; do not show "off".
		daemonDefault = fmt.Sprintf("invalid (config.json sandbox_mode: %v)", cfgModeErr)
	} else if daemonDefaultMode, parseErr := sandbox.ParseMode(rawDaemonMode); parseErr != nil {
		daemonDefault = fmt.Sprintf("invalid (%v)", parseErr)
	} else {
		daemonDefault = string(daemonDefaultMode)
	}

	resolveEffective := func(configured string) (string, string) {
		if configured == "" {
			return "default", daemonDefault
		}
		norm, parseErr := parseOperatorProfileSandboxMode(configured)
		if parseErr != nil {
			return configured, "invalid"
		}
		return norm, norm
	}

	var views []runtimeProfileSandboxView
	if len(args) == 1 {
		profileID := strings.TrimSpace(args[0])
		if profileID == "" {
			return fmt.Errorf("profile ID is required")
		}
		configured, effective := resolveEffective(cfg.RuntimeProfileSandboxModes[profileID])
		views = append(views, runtimeProfileSandboxView{
			ProfileID:      profileID,
			ConfiguredMode: configured,
			EffectiveMode:  effective,
		})
	} else {
		ids := make([]string, 0, len(cfg.RuntimeProfileSandboxModes))
		for id := range cfg.RuntimeProfileSandboxModes {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			configured, effective := resolveEffective(cfg.RuntimeProfileSandboxModes[id])
			views = append(views, runtimeProfileSandboxView{
				ProfileID:      id,
				ConfiguredMode: configured,
				EffectiveMode:  effective,
			})
		}
	}

	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, map[string]any{
			"daemon_default": daemonDefault,
			"restart_note":   "Changes require a daemon restart to take effect.",
			"profiles":       views,
		})
	}

	fmt.Printf("Daemon default (MULTICA_SANDBOX_MODE): %s\n", daemonDefault)
	if len(views) == 0 {
		fmt.Println("No per-machine runtime profile sandbox overrides set.")
		return nil
	}
	headers := []string{"PROFILE_ID", "CONFIGURED_MODE", "EFFECTIVE_MODE"}
	rows := make([][]string, 0, len(views))
	for _, v := range views {
		rows = append(rows, []string{v.ProfileID, v.ConfiguredMode, v.EffectiveMode})
	}
	cli.PrintTable(os.Stdout, headers, rows)
	fmt.Println("Note: Changes require a daemon restart to take effect.")
	return nil
}

func runRuntimeProfileClearSandbox(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("runtime profile clear-sandbox"); err != nil {
		return err
	}
	profileID := strings.TrimSpace(args[0])
	if profileID == "" {
		return fmt.Errorf("profile ID is required")
	}

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return fmt.Errorf("load CLI config: %w", err)
	}
	if _, ok := cfg.RuntimeProfileSandboxModes[profileID]; !ok {
		fmt.Printf("No per-machine sandbox mode override set for runtime profile %s.\n", profileID)
		return nil
	}
	delete(cfg.RuntimeProfileSandboxModes, profileID)
	if len(cfg.RuntimeProfileSandboxModes) == 0 {
		cfg.RuntimeProfileSandboxModes = nil
	}
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return fmt.Errorf("save CLI config: %w", err)
	}
	fmt.Printf("Cleared sandbox mode override for runtime profile %s on this machine.\n", profileID)
	fmt.Println("Restart the daemon for the change to take effect.")
	return nil
}
