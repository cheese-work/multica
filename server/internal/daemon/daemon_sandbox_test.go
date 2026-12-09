package daemon

import (
	"encoding/json"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestDaemonSandboxRegistrationPayload(t *testing.T) {
	state := daemonSandboxState(Config{SandboxMode: sandbox.ModeOff}, false)
	raw, err := json.Marshal(protocol.DaemonRegisterPayload{DaemonSandbox: &state})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	statePayload, ok := got["daemon_sandbox"].(map[string]any)
	if !ok || statePayload["mode"] != "off" || statePayload["isolated"] != false || statePayload["broker"] != "off" {
		t.Fatalf("off registration state = %s", raw)
	}
	paths, ok := statePayload["unsandboxed_paths"].([]any)
	if !ok {
		t.Fatalf("unsandboxed_paths missing or invalid: %s", raw)
	}
	if len(paths) != 0 {
		t.Fatalf("unrouted task launch paths = %v, want none", paths)
	}
}

func TestDaemonSandboxReadyBrokerRequiresIsolation(t *testing.T) {
	cfg := Config{SandboxMode: sandbox.ModeOn, Broker: &BrokerConfig{}}
	if got := daemonSandboxState(cfg, false).Broker; got != "unconfigured" {
		t.Fatalf("broker without isolation = %q, want unconfigured", got)
	}
	if got := daemonSandboxState(cfg, true).Broker; got != "ready" {
		t.Fatalf("broker with isolation = %q, want ready", got)
	}
	if got := daemonSandboxState(cfg, true).UnsandboxedPaths; got == nil || len(got) != 0 {
		t.Fatalf("isolated registration unrouted paths = %v, want empty array", got)
	}
}
