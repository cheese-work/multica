package daemon

import (
	"context"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/localenv"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

const supervisorTrackTimeout = 5 * time.Second

type supervisorCaller interface {
	Call(context.Context, supervisor.ServiceRequestPayload) (supervisor.ServiceResponsePayload, error)
}

// supervisorCaller returns the supervisor service client of a supervised
// worker, or nil for a standalone daemon, which owns its data services itself.
func (d *Daemon) supervisorCaller() supervisorCaller {
	if !d.cfg.WorkerMode {
		return nil
	}
	client, _ := d.cfg.BudgetClient.(supervisorCaller)
	return client
}

// dataLoops are the loops that write terminal reports, renew the token and
// tick environments. A supervised worker runs none: the supervisor owns them,
// so overlapping generations never write twice.
func (d *Daemon) dataLoops() []func(context.Context) {
	if d.supervisorCaller() != nil {
		return nil
	}
	return []func(context.Context){d.terminalReportReplayLoop, d.tokenRenewalLoop, d.environments.run}
}

func (d *Daemon) startDataLoops(ctx context.Context) {
	for _, run := range d.dataLoops() {
		go run(ctx)
	}
}

// trackEnvironmentTask registers a running task's env root so servers started
// inside it are attributed to it. A supervised worker registers with the
// supervisor, which drops the entry when the task ends or the generation exits.
func (d *Daemon) trackEnvironmentTask(envRoot string, task localenv.Task) func() {
	if d.supervisorCaller() == nil {
		return d.environments.trackTask(envRoot, task)
	}
	task.RootDir = envRoot
	ctx, cancel := context.WithTimeout(context.Background(), supervisorTrackTimeout)
	defer cancel()
	if _, err := d.supervisorEnvironmentCall(ctx, supervisorEnvironmentRequest{Task: task, Action: "track"}); err != nil {
		d.logger.Warn("environments: register task with supervisor failed", "task_id", task.TaskID, "error", err)
		return func() {}
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), supervisorTrackTimeout)
		defer cancel()
		if _, err := d.supervisorEnvironmentCall(ctx, supervisorEnvironmentRequest{Task: task, Action: "untrack"}); err != nil {
			d.logger.Debug("environments: release task with supervisor failed", "task_id", task.TaskID, "error", err)
		}
	}
}

func (d *Daemon) reportDeclaredEnvironments(ctx context.Context, taskID, envRoot string) {
	if d.supervisorCaller() == nil {
		d.environments.reportDeclared(ctx, taskID, envRoot)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), supervisorTrackTimeout)
	defer cancel()
	call := supervisorEnvironmentRequest{Task: localenv.Task{TaskID: taskID, RootDir: envRoot}, Action: "declare"}
	if _, err := d.supervisorEnvironmentCall(ctx, call); err != nil {
		d.logger.Debug("environments: report declared environments via supervisor failed", "task_id", taskID, "error", err)
	}
}

func (d *Daemon) claimEnvironmentCommands(ctx context.Context, runtimeID string) {
	if d.supervisorCaller() == nil {
		d.environments.claimCommands(ctx, runtimeID)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, supervisorTrackTimeout)
	defer cancel()
	if _, err := d.supervisorEnvironmentCall(ctx, supervisorEnvironmentRequest{RuntimeID: runtimeID, Action: "claim_commands"}); err != nil {
		d.logger.Debug("environments: command claim via supervisor failed", "runtime_id", runtimeID, "error", err)
	}
}
