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
