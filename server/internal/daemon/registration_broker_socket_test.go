package daemon

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// A registration sent while an active run's broker socket is gone must not
// say the broker is ready; the run socket is the broker's real state.
func TestRegistrationReportsMissingRunBrokerSocket(t *testing.T) {
	fx := newProfileRegisterFixture(t, nil, http.StatusOK)
	d := fx.daemon
	d.cfg.SandboxMode = sandbox.ModeOn
	d.cfg.Broker = &BrokerConfig{}
	d.sandboxState = daemonSandboxState(d.cfg, true)
	if d.sandboxState.Broker != "ready" {
		t.Fatalf("fixture broker = %q, want ready", d.sandboxState.Broker)
	}

	sock := filepath.Join(t.TempDir(), "b.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	d.registerActiveRepoCheckoutTask("tok", activeRepoCheckoutTask{Broker: &runBroker{Socket: sock}})
	builtins := []map[string]string{{"type": "claude", "name": "Claude", "version": "9.9.9", "status": "online"}}

	register := func() string {
		t.Helper()
		if _, _, err := d.registerRuntimesForWorkspaceBatchLocked(context.Background(), "ws-1", builtins); err != nil {
			t.Fatal(err)
		}
		if fx.sentSandbox == nil {
			t.Fatal("register request omitted daemon_sandbox")
		}
		return fx.sentSandbox.Broker
	}

	if got := register(); got != "ready" {
		t.Fatalf("broker with live socket = %q, want ready", got)
	}
	_ = os.Remove(sock)
	if got := register(); got != "unavailable" {
		t.Fatalf("broker with the run socket removed = %q, want unavailable", got)
	}
	d.clearActiveRepoCheckoutTask("tok")
	if got := register(); got != "ready" {
		t.Fatalf("broker after the run ended = %q, want ready", got)
	}
}

// An already-registered runtime must not keep saying "ready" after its run
// broker socket disappears: the heartbeat tick, the daemon's recurring report,
// re-registers the workspace with the new state without a manual register, and
// again when the socket returns.
func TestHeartbeatTickReportsRunBrokerSocketLossAndReturn(t *testing.T) {
	t.Cleanup(stubAgentVersion(t))
	fx := newProfileRegisterFixture(t, nil, http.StatusOK)
	d := fx.daemon
	d.cfg.Agents = map[string]AgentEntry{"qwen": {Path: "/usr/bin/true", Command: "qwen", Model: "m"}}
	d.cfg.SandboxMode = sandbox.ModeOn
	d.cfg.Broker = &BrokerConfig{}
	d.sandboxState = daemonSandboxState(d.cfg, true)

	// A unix socket path is capped near 108 bytes; t.TempDir() is too long here.
	dir, err := os.MkdirTemp("/tmp", "hb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "b.sock")
	listen := func() {
		t.Helper()
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}
	listen()
	d.registerActiveRepoCheckoutTask("tok", activeRepoCheckoutTask{Broker: &runBroker{Socket: sock}})

	// The daemon's normal registration: workspace tracked, runtime known.
	resp, profileSig, _, err := d.registerRuntimesForWorkspaceLocked(context.Background(), "ws-1")
	if err != nil {
		t.Fatal(err)
	}
	d.workspaces["ws-1"] = newWorkspaceState("ws-1", []string{resp.Runtimes[0].ID}, "", nil, nil)
	d.workspaces["ws-1"].profileSetSig = profileSig
	d.runtimeIndex[resp.Runtimes[0].ID] = resp.Runtimes[0]
	rid := resp.Runtimes[0].ID
	if fx.sentSandbox == nil || fx.sentSandbox.Broker != "ready" {
		t.Fatalf("initial registration broker = %+v, want ready", fx.sentSandbox)
	}

	// Nothing changed: the tick must not re-register.
	before := fx.sentSandbox
	d.runHeartbeatTick(context.Background(), rid)
	if fx.sentSandbox != before {
		t.Fatal("tick re-registered although the broker state did not change")
	}

	_ = os.Remove(sock)
	d.runHeartbeatTick(context.Background(), rid)
	if fx.sentSandbox == before || fx.sentSandbox.Broker != "unavailable" {
		t.Fatalf("after socket loss the tick reported %+v, want a new registration with broker unavailable", fx.sentSandbox)
	}

	// Still gone: no repeat registration.
	lost := fx.sentSandbox
	d.runHeartbeatTick(context.Background(), rid)
	if fx.sentSandbox != lost {
		t.Fatal("tick re-registered although the unavailable state was already reported")
	}

	listen()
	d.runHeartbeatTick(context.Background(), rid)
	if fx.sentSandbox == lost || fx.sentSandbox.Broker != "ready" {
		t.Fatalf("after the socket returned the tick reported %+v, want a new registration with broker ready", fx.sentSandbox)
	}
}
