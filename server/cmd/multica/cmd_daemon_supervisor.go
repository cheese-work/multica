package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
	logger_pkg "github.com/multica-ai/multica/server/internal/logger"
)

// daemonSupervisorOptions is what the supervisor host needs from the command
// line, resolved before it starts.
type daemonSupervisorOptions struct {
	Executable string
	ServerURL  string
	Version    string
	Commit     string
}

// daemonSupervisorUnsupportedFlags are the per-run tuning flags of
// `daemon start`. A supervised worker is launched with only its profile, so it
// cannot honor them; setting one fails instead of being dropped without a word.
// Their environment variables and the persisted profile config apply to the
// worker as they do for any daemon.
var daemonSupervisorUnsupportedFlags = []string{
	"daemon-id", "device-name", "runtime-name", "workspaces-root",
	"poll-interval", "ws-claim-poll-interval", "heartbeat-interval",
	"agent-timeout", "agent-idle-watchdog", "agent-tool-watchdog",
	"codex-semantic-inactivity-timeout", "codex-handshake-timeout",
	"max-concurrent-tasks",
}

// runDaemonSupervisorHost runs the supervisor for a profile until it stops.
// Tests replace it.
var runDaemonSupervisorHost = hostDaemonSupervisor

func daemonSupervisorRequested(cmd *cobra.Command) bool {
	on, _ := cmd.Flags().GetBool("supervisor")
	return on
}

// requireDaemonSupervisorSupported refuses --supervisor where it cannot run or
// where a flag could not be honored. Only the opt-in path calls it.
func requireDaemonSupervisorSupported(cmd *cobra.Command) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("daemon start --supervisor is supported on Linux only")
	}
	var set []string
	for _, name := range daemonSupervisorUnsupportedFlags {
		if cmd.Flags().Changed(name) {
			set = append(set, "--"+name)
		}
	}
	if len(set) > 0 {
		return fmt.Errorf("daemon start --supervisor does not support %s; set the matching environment variable or profile config instead", strings.Join(set, ", "))
	}
	return nil
}

// daemonSupervisorConfig builds the supervisor for a profile. It takes over the
// profile's state directory, pid and port records and daemon.log, so every
// reader of those keeps working. Worker output is the daemon log.
func daemonSupervisorConfig(profile string, o daemonSupervisorOptions) (supervisor.Config, error) {
	dir := daemonDirForProfile(profile)
	if dir == "" {
		return supervisor.Config{}, errors.New("resolve daemon profile directory")
	}
	fileCfg, _ := cli.LoadCLIConfigForProfile(profile)
	// The same sources as the worker's own config, so the supervisor's budget
	// and the worker agree on the cap.
	maxTasks, reservedOverride := daemonWorkerConcurrency(fileCfg)
	maxTasks, err := daemon.EffectiveMaxConcurrentTasks(maxTasks)
	if err != nil {
		return supervisor.Config{}, err
	}
	reserved, err := daemon.EffectiveReservedChatSlots(reservedOverride, maxTasks)
	if err != nil {
		return supervisor.Config{}, err
	}
	rotator := newDaemonLogRotator(daemonLogPathForProfile(profile), fileCfg)
	return supervisor.Config{
		Profile:             profile,
		StateDir:            dir,
		WorkerBinary:        o.Executable,
		ResolveWorkerBinary: func() (string, error) { return resolveDaemonReloadBinary(o.Executable) },
		WorkerArgs:          []string{supervisor.WorkerHelperArg, "--profile", profile},
		WorkerEnv:           []string{"MULTICA_SERVER_URL=" + o.ServerURL},
		HealthPort:          resolveHealthPort(profile),
		CLIVersion:          o.Version,
		CLICommit:           o.Commit,
		MaxConcurrentTasks:  maxTasks,
		ReservedChatSlots:   reserved,
		LogPath:             rotator.Filename,
		LogMaxMegabytes:     rotator.MaxSize,
		LogMaxBackups:       rotator.MaxBackups,
		OnExit:              daemonSupervisorOnExit(profile),
	}, nil
}

// daemonStableExecutable maps a captured executable path to the path that
// survives an upgrade: the stable install path a worker probes for its reload.
// Tests replace it.
var daemonStableExecutable = cli.StableSelfExecutable

// resolveDaemonReloadBinary is the file a worker reload starts. The worker
// compares itself with the stable install path, so the supervisor follows the
// same path: after an upgrade the captured path may be removed or may still name
// the previous version, while the stable path names the new one. The supervisor
// only starts regular files, so the symlink is resolved here, per request.
func resolveDaemonReloadBinary(captured string) (string, error) {
	return filepath.EvalSymlinks(daemonStableExecutable(captured))
}

// daemonSupervisorOnExit records the final shutdown outcome that `daemon stop`
// reads once the profile lock is free. Cleanup is confirmed only when every
// worker generation stopped without error: the supervisor reports a clean stop
// as exactly context.Canceled or nil, and anything else carries a worker that
// did not stop cleanly.
func daemonSupervisorOnExit(profile string) func(error) {
	return func(runErr error) {
		clean := runErr == nil || runErr == context.Canceled //nolint:errorlint // a joined error that wraps Canceled still carries a worker failure
		_ = writeDaemonShutdownResult(profile, daemonShutdownResult{PID: os.Getpid(), CleanupConfirmed: clean})
	}
}

func hostDaemonSupervisor(profile string, o daemonSupervisorOptions) error {
	cfg, err := daemonSupervisorConfig(profile, o)
	if err != nil {
		return err
	}
	id, err := supervisor.VerifyBinaryFile(cfg.WorkerBinary, "")
	if err != nil {
		return fmt.Errorf("verify worker binary: %w", err)
	}
	cfg.ExpectedHash = id.Digest
	// Runs while the supervisor holds the profile lock: until the final result
	// is written, a stop must not read a previous run's confirmation.
	var services *daemon.SupervisorDataServices
	cfg.StartServices = func(ctx context.Context) (func(), error) {
		if err := writeDaemonShutdownResult(profile, daemonShutdownResult{PID: os.Getpid()}); err != nil {
			return nil, fmt.Errorf("initialize daemon shutdown result: %w", err)
		}
		// Resolve the same profile, daemon identity and server as the worker,
		// only after acquiring the profile lock.
		dataCfg, err := daemonWorkerConfig(profile, o.ServerURL)
		if err != nil {
			return nil, err
		}
		logger := logger_pkg.NewWriterLoggerDefault("supervisor", os.Stderr, resolveDaemonLogLevel(""), true)
		services = daemon.NewSupervisorDataServices(dataCfg, logger)
		return services.Start(ctx)
	}
	cfg.ServiceHandler = func(gen string, req supervisor.ServiceRequestPayload) supervisor.ServiceResponsePayload {
		return services.Handle(gen, req)
	}
	cfg.ServiceGenerationDone = func(gen string) {
		services.GenerationDone(gen)
	}
	sup, err := supervisor.New(cfg)
	if err != nil {
		return err
	}
	ctx, stop := notifyShutdownContext(context.Background())
	defer stop()
	if err := sup.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// daemonSupervisorForeground is the opt-in branch of `daemon start --foreground`.
func daemonSupervisorForeground(cmd *cobra.Command, profile string) error {
	if err := requireDaemonSupervisorSupported(cmd); err != nil {
		return err
	}
	// The supervisor does not write daemon.log itself: the workers do, through
	// the supervisor's rotating sink. Its own raw output goes to the crash sink.
	if !logger_pkg.StderrIsTerminal() {
		repointStdioToErrLog(daemonStderrLogPathForProfile(profile))
	}
	exe, err := daemonExecutable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	return runDaemonSupervisorHost(profile, daemonSupervisorOptions{
		Executable: exe,
		ServerURL:  resolveDaemonServerURL(cmd, profile),
		Version:    version,
		Commit:     buildCommit,
	})
}
