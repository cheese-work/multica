package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// runBackgroundTask runs an output_only background task (CHE-4101) in full
// isolation. It is a separate path, not a flag inside runTask, so nothing
// from the normal pipeline (skills, MCP, repos, runtime brief, task token,
// resume, custom args) can reach the run.
//
// The provider gets: a new empty workdir, the bounded prompt from the task
// context, the agent's model and custom_env, and the provider's no-tool
// launch mode. It gets no MULTICA_* env, no skills, no MCP config and no repo.
func (d *Daemon) runBackgroundTask(ctx context.Context, task Task, provider string, policy resolvedRunSandboxPolicy, taskLog *slog.Logger) (TaskResult, error) {
	if reason := agent.OutputOnlyIneligibleReason(provider); reason != "" {
		return TaskResult{}, fmt.Errorf("output_only background job %q refused: %s", task.BackgroundJob, reason)
	}
	// A custom runtime profile launches an arbitrary command that only speaks
	// the provider's protocol; its tool flags are unverified.
	if _, custom := d.customProfileLaunchForRuntime(task.RuntimeID); custom || policy.SelectedProfile {
		return TaskResult{}, fmt.Errorf("output_only background job %q refused: custom runtime profile commands have no verified no-tool mode", task.BackgroundJob)
	}
	entry, ok := d.agents()[provider]
	if !ok {
		return TaskResult{}, fmt.Errorf("no agent configured for provider %q", provider)
	}
	var resolvedVersion string
	var err error
	entry, resolvedVersion, err = d.resolveAgentEntryForLaunch(ctx, provider, entry)
	if err != nil {
		return TaskResult{}, err
	}

	env, err := execenv.PrepareBackground(execenv.PrepareParams{
		WorkspacesRoot: d.cfg.WorkspacesRoot,
		WorkspaceID:    task.WorkspaceID,
		TaskID:         task.ID,
	}, d.logger)
	if err != nil {
		return TaskResult{}, fmt.Errorf("prepare background environment: %w", err)
	}
	defer env.ReleaseLock()

	// Acknowledge the start before the provider launches. The server sweep
	// fails a claimed but unstarted background task with bg_claim_timeout, so
	// without this call every output_only run is discarded. A rejected claim
	// is discarded by handleTask; other errors take its FailTask path.
	if _, err := d.startTaskWithCurrentClaim(ctx, task); err != nil {
		return TaskResult{}, fmt.Errorf("start task failed: %w", err)
	}

	model := entry.Model
	var customEnv map[string]string
	if task.Agent != nil {
		if task.Agent.Model != "" {
			model = task.Agent.Model
		}
		customEnv = task.Agent.CustomEnv
	}
	agentEnv := map[string]string{}
	if policy.Mode == sandbox.ModeOn && os.Getenv("PATH") != "" {
		path := os.Getenv("PATH")
		agentEnv["PATH"] = path
	}
	customEnv = sanitizeCustomEnvForMode(policy.Mode, customEnv)
	layerCustomEnvAndHermesHome(agentEnv, customEnv, "", d.logger)
	userHome, _ := os.UserHomeDir()
	homeDone, err := applyRestrictedHome(policy.Mode, homeLayout{
		RootDir: env.RootDir, UserHome: userHome, Provider: provider,
	}, agentEnv, taskLog)
	if err != nil {
		return TaskResult{}, fmt.Errorf("prepare restricted home: %w", err)
	}
	defer homeDone()

	agentExe, lookErr := exec.LookPath(entry.Path)
	if lookErr != nil {
		agentExe = entry.Path
	}
	launch, err := d.startIsolatedTaskLaunchForPolicy(policy, provider, env.WorkDir, env.RootDir, agentEnv["HOME"], agentExe, agentEnv, nil, taskLog)
	if err != nil {
		return TaskResult{}, fmt.Errorf("prepare sandbox launch: %w", err)
	}
	defer launch.Close(taskLog)
	var launchHook agent.LaunchHook
	if launch != nil {
		launchHook = launch.hook
	}
	restrictedEnv := policy.RestrictedEnv
	backend, err := agent.ResolveBackend(provider, agent.Config{
		ExecutablePath: entry.Path, CLIVersion: resolvedVersion, Env: agentEnv, RestrictedEnv: &restrictedEnv,
		Logger: d.logger, TaskID: task.ID, RuntimeID: task.RuntimeID,
		DaemonVersion: d.cfg.CLIVersion, BuiltinRuntime: true, Launch: launchHook,
	})
	if err != nil {
		return TaskResult{}, fmt.Errorf("create agent backend: %w", err)
	}

	taskLog.Info("starting output_only background run", "provider", provider, "job", task.BackgroundJob, "model", model)
	var msgSeq atomic.Int32
	result, _, err := d.executeAndDrain(ctx, backend, BuildPrompt(task, provider), agent.ExecOptions{
		OutputOnly: true,
		Cwd:        env.WorkDir,
		Model:      model,
		Timeout:    taskRunTimeout(d.cfg.AgentTimeout, task),
	}, taskLog, task.ID, "", &msgSeq)
	if err != nil {
		return TaskResult{}, err
	}

	out := TaskResult{Status: "completed", Comment: result.Output, WorkDir: env.WorkDir, EnvRoot: env.RootDir}
	for model, u := range result.Usage {
		out.Usage = append(out.Usage, TaskUsageEntry{
			Provider: provider, Model: model,
			InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
			CacheWrite1hTokens: u.CacheWrite1hTokens,
			CostUSDTicks:       u.CostUSDTicks,
		})
	}
	if result.Status != "completed" {
		msg := result.Error
		if msg == "" {
			msg = fmt.Sprintf("%s ended with status %q", provider, result.Status)
		}
		out.Status, out.Comment = "blocked", msg
		out.FailureReason = taskfailure.Classify(msg).String()
		if result.Status == "timeout" {
			// The run deadline is the job's own: the server moves the chain to
			// the next slot instead of retrying (CHE-4103).
			out.FailureReason = taskfailure.ReasonBgRunTimeout.String()
		}
	}
	return out, nil
}
