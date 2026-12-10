package daemon

import (
	"context"
	"os"

	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type daemonLaunchPath struct {
	name   string
	routed bool
}

// Keep task launch paths together so registration reports the same routing
// inventory that the daemon's launch paths implement.
var daemonLaunchPaths = []daemonLaunchPath{
	{name: "agent", routed: true},
	{name: "background", routed: true},
	{name: "script", routed: true},
}

func daemonSandboxState(cfg Config, isolated bool) protocol.DaemonSandboxState {
	return daemonSandboxStateForMode(effectiveDaemonSandboxMode(cfg.SandboxMode), cfg, isolated)
}

func daemonSandboxStateForMode(mode sandbox.Mode, cfg Config, launcherIsolated bool) protocol.DaemonSandboxState {
	mode = effectiveDaemonSandboxMode(mode)
	isolated := false
	brokerState := "off"
	if mode == sandbox.ModeOn {
		isolated = launcherIsolated
		brokerState = "unconfigured"
		if isolated && cfg.Broker != nil {
			brokerState = "ready"
		}
	}
	unsandboxed := make([]string, 0, len(daemonLaunchPaths))
	for _, path := range daemonLaunchPaths {
		if !path.routed {
			unsandboxed = append(unsandboxed, path.name)
		}
	}
	return protocol.DaemonSandboxState{
		Mode:             string(mode),
		Isolated:         isolated,
		Broker:           brokerState,
		UnsandboxedPaths: unsandboxed,
	}
}

// sandboxStateWithBrokerSocket is the state a run reports for its own broker:
// "ready" holds only while the run's socket is on disk.
func sandboxStateWithBrokerSocket(state protocol.DaemonSandboxState, socket string) protocol.DaemonSandboxState {
	if state.Broker != "ready" {
		return state
	}
	if fi, err := os.Stat(socket); err != nil || fi.Mode()&os.ModeSocket == 0 {
		state.Broker = "unavailable"
	}
	return state
}

// withRunBrokerSockets is the state a registration reports: the startup state,
// or "unavailable" while any active run's broker socket is gone. The server
// reads "unavailable" as no sandbox, so the runtime stops being claimable for
// brokered work until the next registration after that run ends.
func (d *Daemon) withRunBrokerSockets(state protocol.DaemonSandboxState) protocol.DaemonSandboxState {
	d.repoCheckoutTasksMu.RLock()
	defer d.repoCheckoutTasksMu.RUnlock()
	for _, task := range d.repoCheckoutTasks {
		if task.Broker == nil {
			continue
		}
		if state = sandboxStateWithBrokerSocket(state, task.Broker.Socket); state.Broker == "unavailable" {
			break
		}
	}
	return state
}

// reportBrokerStateChange re-registers every workspace whose last accepted
// registration carried a different broker state than the one the daemon would
// report now, so a missing run socket (and its return) reaches the server
// without a manual registration. It re-registers the way profile drift does,
// with no RecoverOrphans, and a failed attempt is retried by the next tick.
func (d *Daemon) reportBrokerStateChange(ctx context.Context) {
	current := d.withRunBrokerSockets(d.sandboxState).Broker
	d.mu.Lock()
	ids := make([]string, 0, len(d.workspaces))
	for id := range d.workspaces {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	for _, id := range ids {
		if sent, ok := d.sentBroker.Load(id); !ok || sent == current {
			continue
		}
		err := d.withWorkspaceRegisterLock(id, func() error {
			// A concurrent tick may have reported it while this one waited.
			if sent, _ := d.sentBroker.Load(id); sent == d.withRunBrokerSockets(d.sandboxState).Broker {
				return nil
			}
			return d.applyProfileDriftRegistration(ctx, id)
		})
		if err != nil && ctx.Err() == nil {
			d.logger.Warn("report broker state change failed", "workspace_id", id, "broker", current, "error", err)
		}
	}
}
