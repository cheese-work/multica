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
	{name: "background", routed: false},
	{name: "script", routed: false},
}

func daemonSandboxState(cfg Config, isolated bool) protocol.DaemonSandboxState {
	brokerState := "off"
	if cfg.SandboxMode == sandbox.ModeOn {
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
		Mode:             string(cfg.SandboxMode),
		Isolated:         isolated,
		Broker:           brokerState,
		UnsandboxedPaths: unsandboxed,
	}
}
