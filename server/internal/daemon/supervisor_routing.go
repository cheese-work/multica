package daemon

import (
	"context"

	"github.com/multica-ai/multica/server/internal/daemon/localenv"
)

// startDataLoops starts the loops that write terminal reports, renew the token
// and tick environments.
func (d *Daemon) startDataLoops(ctx context.Context) {
	for _, run := range d.dataLoops() {
		go run(ctx)
	}
}

func (d *Daemon) dataLoops() []func(context.Context) {
	return []func(context.Context){d.terminalReportReplayLoop, d.tokenRenewalLoop, d.environments.run}
}

func (d *Daemon) trackEnvironmentTask(envRoot string, task localenv.Task) func() {
	return d.environments.trackTask(envRoot, task)
}

func (d *Daemon) reportDeclaredEnvironments(ctx context.Context, taskID, envRoot string) {
	d.environments.reportDeclared(ctx, taskID, envRoot)
}

func (d *Daemon) claimEnvironmentCommands(ctx context.Context, runtimeID string) {
	d.environments.claimCommands(ctx, runtimeID)
}
