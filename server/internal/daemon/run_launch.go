package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/credentialexec"
)

// runLauncher is the part of *sandbox.Launcher runTask uses under enforcement
// on. An interface so a test can record the specs it is handed.
type runLauncher interface {
	Wrap(cmd *exec.Cmd, spec sandbox.Spec) (*sandbox.Run, error)
	SelfCheck(ctx context.Context) error
}

func prepareTaskCredentialBoundary(ctx context.Context, root, provider, executable, helper string, binding credentialexec.Binding, env map[string]string) (*credentialexec.Boundary, error) {
	keyName, baseName, baseURL := "", "", ""
	bearer := false
	switch provider {
	case "claude":
		keyName, baseName, baseURL = "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "https://api.anthropic.com"
		if env[keyName] == "" && env["ANTHROPIC_AUTH_TOKEN"] != "" {
			keyName, bearer = "ANTHROPIC_AUTH_TOKEN", true
		}
	case "codex":
		keyName, baseName, baseURL = "OPENAI_API_KEY", "OPENAI_BASE_URL", "https://api.openai.com"
	default:
		return nil, fmt.Errorf("%w: provider %q has no mediated API-key route", credentialexec.ErrUnavailable, provider)
	}
	key := env[keyName]
	if key == "" {
		return nil, fmt.Errorf("%w: mediated provider credential is missing", credentialexec.ErrUnavailable)
	}
	if configured := strings.TrimSpace(env[baseName]); configured != "" {
		baseURL = configured
	}
	boundary, err := credentialexec.Prepare(ctx, credentialexec.Spec{Root: filepath.Join(root, "credential-boundary"), Binding: binding, Provider: provider, Executable: executable, HelperExecutable: helper})
	if err != nil {
		return nil, err
	}
	if err := boundary.BindGateway(ctx, credentialexec.GatewayCredential{Binding: binding, BaseURL: baseURL, Key: key, Bearer: bearer}); err != nil {
		_ = boundary.Close()
		return nil, err
	}
	delete(env, "ANTHROPIC_API_KEY")
	delete(env, "ANTHROPIC_AUTH_TOKEN")
	delete(env, "OPENAI_API_KEY")
	delete(env, "ANTHROPIC_BASE_URL")
	delete(env, "OPENAI_BASE_URL")
	for name, value := range boundary.GatewayEnvironment() {
		env[name] = value
	}
	return boundary, nil
}

// errSandboxProviderUnsupported: under enforcement on only claude and codex
// have a tested sandbox launch; any other provider is refused before start.
var errSandboxProviderUnsupported = errors.New("sandbox: enforcement on supports only claude and codex runs")

// newRunLauncher builds the daemon's one launcher (CHE-6504). Only enforcement
// on has one; off and audit keep the plain launch.
func newRunLauncher(mode sandbox.Mode, logger *slog.Logger) runLauncher {
	if mode != sandbox.ModeOn {
		return nil
	}
	exe, _ := os.Executable() // serves the in-sandbox bridge (sandbox.BridgeHelperArg)
	return &sandbox.Launcher{Mode: sandbox.ModeOn, BridgeExe: exe, Logger: logger}
}

// isolated reports whether runs sit behind enforced filesystem isolation that
// exposes only the run's own sockets: enforcement on and a launcher whose
// self-check passes. It gates the per-run broker (applyRunBroker).
func (d *Daemon) isolated(ctx context.Context) bool {
	return d.cfg.SandboxMode == sandbox.ModeOn && d.launcher != nil && d.launcher.SelfCheck(ctx) == nil
}

// requireSandboxLaunch stops a task before it starts when enforcement is on and
// it cannot start in the sandbox: an unsupported provider, or a host whose
// self-check fails. Off and audit never refuse. It runs before the background
// and script early returns in runTask so those paths are covered too.
func (d *Daemon) requireSandboxLaunch(ctx context.Context, provider string) error {
	if d.cfg.SandboxMode != sandbox.ModeOn {
		return nil
	}
	if provider != "claude" && provider != "codex" {
		return fmt.Errorf("%w (provider %q)", errSandboxProviderUnsupported, provider)
	}
	return d.requireSandboxLauncher(ctx)
}

func (d *Daemon) requireSandboxLauncher(ctx context.Context) error {
	return d.requireSandboxLauncherForPolicy(ctx, resolvedRunSandboxPolicy{
		Mode:     d.cfg.SandboxMode,
		Launcher: d.launcher,
	})
}

func (d *Daemon) requireSandboxLauncherForPolicy(ctx context.Context, policy resolvedRunSandboxPolicy) error {
	if policy.Mode != sandbox.ModeOn {
		return nil
	}
	if policy.Launcher == nil {
		return fmt.Errorf("%w: no launcher", sandbox.ErrSelfCheck)
	}
	return policy.Launcher.SelfCheck(ctx)
}

// runLaunch is one run's sandbox launch: the egress proxy, the daemon API
// socket and the hook that wraps each process the run's backend starts. Close
// ends them all when the run ends.
type runLaunch struct {
	hook *runLaunchHook

	egress  *runEgress
	stopAPI func()
	apiDir  string
}

// runLaunchHook is the agent.LaunchHook over Launcher.Wrap. The backend may
// start several processes per run (turns, probes); each gets its own cgroup,
// released by Close.
type runLaunchHook struct {
	l          runLauncher
	spec       sandbox.Spec
	optionalRO map[string]bool

	mu   sync.Mutex
	runs []*sandbox.Run
}

func newRunLaunchHook(l runLauncher, spec sandbox.Spec, optionalReadOnly []string) *runLaunchHook {
	var opt map[string]bool
	if len(optionalReadOnly) > 0 {
		opt = make(map[string]bool, len(optionalReadOnly))
		for _, p := range optionalReadOnly {
			if p != "" {
				opt[filepath.Clean(p)] = true
			}
		}
	}
	return &runLaunchHook{l: l, spec: spec, optionalRO: opt}
}

func (h *runLaunchHook) specForWrap() sandbox.Spec {
	spec := h.spec
	if len(h.optionalRO) == 0 || len(spec.ReadOnly) == 0 {
		return spec
	}
	filtered := make([]string, 0, len(spec.ReadOnly))
	for _, p := range spec.ReadOnly {
		if h.optionalRO[p] && !exists(p) {
			continue
		}
		filtered = append(filtered, p)
	}
	spec.ReadOnly = filtered
	return spec
}

func (h *runLaunchHook) Wrap(cmd *exec.Cmd) error {
	run, err := h.l.Wrap(cmd, h.specForWrap())
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.runs = append(h.runs, run)
	h.mu.Unlock()
	return nil
}

func (h *runLaunchHook) close(log *slog.Logger) {
	h.mu.Lock()
	runs := h.runs
	h.runs = nil
	h.mu.Unlock()
	for _, r := range runs {
		if err := r.Close(); err != nil {
			log.Warn("sandbox: run close", "error", err)
		}
	}
}

// Close is safe on nil and on repeat.
func (rl *runLaunch) Close(log *slog.Logger) {
	if rl == nil {
		return
	}
	if rl.hook != nil {
		rl.hook.close(log)
	}
	rl.egress.Close()
	if rl.stopAPI != nil {
		rl.stopAPI()
		rl.stopAPI = nil
		_ = os.RemoveAll(rl.apiDir)
	}
}

// runLaunchInput is what startRunLaunch reads from runTask.
type runLaunchInput struct {
	Task                   Task
	Provider               string
	WorkDir                string
	TempDir                string
	Env                    map[string]string // the agent env, final
	ManagedClaudeConfigDir string
	AgentExe               string
	GuardShimDir           string
	Broker                 *runBroker
	CredentialSocket       string
	DaemonExe              string
	ClaudeSettingsPath     string // task-local claude --settings file, bound read-only
}

func (in runLaunchInput) sandboxInput(egressSocket string, repos []runSandboxRepo) runSandboxInput {
	si := runSandboxInput{
		WorkDir: in.WorkDir, TempDir: in.TempDir, Home: in.Env["HOME"], Env: in.Env,
		CodexHome: in.Env["CODEX_HOME"], ClaudeConfigDir: in.ManagedClaudeConfigDir,
		AgentExe: in.AgentExe, GuardShimDir: in.GuardShimDir, EgressSocket: egressSocket,
		CredentialSocket: in.CredentialSocket,
		DaemonExe:        in.DaemonExe, Repos: repos,
		ClaudeSettingsPath: in.ClaudeSettingsPath,
	}
	if in.Broker != nil {
		si.BrokerSocket, si.BrokerShimDir = in.Broker.Socket, in.Broker.ShimDir
	}
	return si
}

// startRunLaunch prepares one run's launch under enforcement on: the S4 egress
// proxy, the S5 daemon API socket, the S3 spec, and the hook over Launcher.Wrap.
// Off and audit return nil, nil: the hook stays nil and the launch is unchanged.
// A failure stops the run before the agent starts.
func (d *Daemon) startRunLaunch(in runLaunchInput, log *slog.Logger) (*runLaunch, error) {
	return d.startRunLaunchForPolicy(resolvedRunSandboxPolicy{
		Mode:     d.cfg.SandboxMode,
		Launcher: d.launcher,
	}, in, log)
}

func (d *Daemon) startRunLaunchForPolicy(policy resolvedRunSandboxPolicy, in runLaunchInput, log *slog.Logger) (*runLaunch, error) {
	if policy.Mode != sandbox.ModeOn {
		return nil, nil
	}
	if policy.Launcher == nil {
		return nil, fmt.Errorf("%w: no launcher", sandbox.ErrSelfCheck)
	}
	eg, err := startRunEgress(policy.Mode, egressTrustedHosts(d.cfg.ServerBaseURL, in.Provider), log)
	if err != nil {
		return nil, fmt.Errorf("start egress proxy: %w", err)
	}
	rl := &runLaunch{egress: eg}
	fail := func(err error) (*runLaunch, error) { rl.Close(log); return nil, err }

	// Short path: a Unix socket path is limited to about 100 bytes.
	if rl.apiDir, err = os.MkdirTemp("", "mrd-"); err != nil {
		return fail(fmt.Errorf("daemon API dir: %w", err))
	}
	sock, stop, err := d.startRunAPI(rl.apiDir, in.Task.ID)
	if err != nil {
		_ = os.RemoveAll(rl.apiDir)
		rl.apiDir = ""
		return fail(fmt.Errorf("start daemon API: %w", err))
	}
	rl.stopAPI = stop

	repos := make([]runSandboxRepo, 0, len(in.Task.Repos))
	var optionalRO []string
	for _, r := range in.Task.Repos {
		repo := runSandboxRepo{URL: r.URL}
		if d.repoCache != nil {
			repo.Bare = d.repoCache.Lookup(in.Task.WorkspaceID, r.URL)
			if repo.Bare != "" {
				optionalRO = append(optionalRO, repocache.ObjectsDir(repo.Bare))
			}
		}
		repos = append(repos, repo)
	}
	si := in.sandboxInput(eg.Socket, repos)
	spec, notes := buildRunSandboxSpec(si)
	for _, n := range notes {
		log.Info(n)
	}
	spec.DaemonSocket, spec.DaemonPort = sock, in.Env["MULTICA_DAEMON_PORT"]
	spec.CredentialSocket = in.CredentialSocket
	rl.hook = newRunLaunchHook(policy.Launcher, spec, optionalRO)
	return rl, nil
}

// startIsolatedTaskLaunch wraps background and script tasks without exposing
// the normal run's broker or daemon API socket.
func (d *Daemon) startIsolatedTaskLaunch(provider, workDir, tempDir, home, agentExe string, env map[string]string, extraReadOnly []string, log *slog.Logger) (*runLaunch, error) {
	return d.startIsolatedTaskLaunchForPolicy(resolvedRunSandboxPolicy{
		Mode:     d.cfg.SandboxMode,
		Launcher: d.launcher,
	}, provider, workDir, tempDir, home, agentExe, env, extraReadOnly, log)
}

func (d *Daemon) startIsolatedTaskLaunchForPolicy(policy resolvedRunSandboxPolicy, provider, workDir, tempDir, home, agentExe string, env map[string]string, extraReadOnly []string, log *slog.Logger) (*runLaunch, error) {
	if policy.Mode != sandbox.ModeOn {
		return nil, nil
	}
	if policy.Launcher == nil {
		return nil, fmt.Errorf("%w: no launcher", sandbox.ErrSelfCheck)
	}
	eg, err := startRunEgress(policy.Mode, egressTrustedHosts(d.cfg.ServerBaseURL, provider), log)
	if err != nil {
		return nil, fmt.Errorf("start egress proxy: %w", err)
	}
	spec, notes := buildRunSandboxSpec(runSandboxInput{
		WorkDir: workDir, TempDir: tempDir, Home: home, Env: env,
		AgentExe: agentExe, EgressSocket: eg.Socket, NoDaemonAPI: true, ExtraReadOnly: extraReadOnly,
	})
	for _, note := range notes {
		log.Info(note)
	}
	return &runLaunch{egress: eg, hook: &runLaunchHook{l: policy.Launcher, spec: spec}}, nil
}
