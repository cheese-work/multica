package daemon

import (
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
