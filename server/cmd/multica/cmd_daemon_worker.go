package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
	logger_pkg "github.com/multica-ai/multica/server/internal/logger"
)

// parseDaemonWorkerArgs accepts the one argument a supervisor passes a worker:
// an optional --profile. Anything else is refused.
func parseDaemonWorkerArgs(args []string) (profile string, ok bool) {
	switch {
	case len(args) == 0:
		return "", true
	case len(args) == 2 && args[0] == "--profile":
		return args[1], true
	case len(args) == 1 && strings.HasPrefix(args[0], "--profile="):
		return strings.TrimPrefix(args[0], "--profile="), true
	}
	return "", false
}

// daemonWorkerConcurrency is the task cap and chat reservation `daemon start`
// takes from the persisted profile config when no flag or environment variable
// overrides them. A worker and its supervisor must resolve them identically.
func daemonWorkerConcurrency(fileCfg cli.CLIConfig) (maxTasks, reservedChatSlots int) {
	return resolveDaemonIntOverride(0, "MULTICA_DAEMON_MAX_CONCURRENT_TASKS", fileCfg.MaxConcurrentTasks), fileCfg.ReservedChatSlots
}

// daemonWorkerConfig resolves the configuration of a supervised worker from the
// profile, the environment and the persisted CLI config, with the same
// precedence `daemon start` uses for the server URL and the workspaces root.
// Settings that `daemon start` takes as flags keep their environment and
// built-in defaults here.
func daemonWorkerConfig(profile, serverURL string) (daemon.Config, error) {
	fileCfg, _ := cli.LoadCLIConfigForProfile(profile)
	if serverURL == "" {
		serverURL = fileCfg.ServerURL
	}
	workspacesRoot, err := resolveWorkspacesRootForProfile(profile, "")
	if err != nil {
		return daemon.Config{}, err
	}
	maxTasks, reservedChatSlots := daemonWorkerConcurrency(fileCfg)
	cfg, err := daemon.LoadConfig(daemon.Overrides{
		ServerURL:          serverURL,
		WorkspacesRoot:     workspacesRoot,
		Profile:            profile,
		HealthPort:         healthPortForProfile(profile),
		MaxConcurrentTasks: maxTasks,
		ReservedChatSlots:  reservedChatSlots,
	})
	if err != nil {
		return daemon.Config{}, err
	}
	cfg.CLIVersion = version
	cfg.CLICommit = buildCommit
	cfg.LaunchedBy = os.Getenv("MULTICA_LAUNCHED_BY")
	return cfg, nil
}

// runDaemonWorker is the worker a supervisor starts, hands over to and stops.
// It refuses to run without the supervisor's inherited channel, before it reads
// or writes any config or state, and nothing in the default start path
// launches it.
func runDaemonWorker(args []string) int {
	profile, ok := parseDaemonWorkerArgs(args)
	if !ok {
		fmt.Fprintln(os.Stderr, "daemon worker accepts only --profile <name>")
		return 2
	}
	logger := logger_pkg.NewWriterLoggerDefault("daemon", os.Stderr, resolveDaemonLogLevel(""), true)
	loadConfig := func() (daemon.Config, error) {
		return daemonWorkerConfig(profile, os.Getenv("MULTICA_SERVER_URL"))
	}
	if err := daemon.RunSupervisedWorker(context.Background(), os.Getenv, loadConfig, logger); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
