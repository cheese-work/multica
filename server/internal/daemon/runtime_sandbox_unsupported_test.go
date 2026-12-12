package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// Under sandbox enforcement on, only claude and codex have a sandboxed launch.
// A built-in runtime of any other provider must not register or stay online:
// every task routed to it would be refused at run time with
// errSandboxProviderUnsupported, so the daemon reports it unavailable at probe
// time instead (CHE-12598).
func TestDetectBuiltinRuntimes_SandboxOnDemotesUnsupportedProvider(t *testing.T) {
	d := freshDaemon("")
	d.cfg.SandboxMode = sandbox.ModeOn
	d.cfg.Agents = map[string]AgentEntry{"antigravity": {Path: "/nonexistent/antigravity", Command: "antigravity"}}

	runtimes, demotable, unavailable := d.detectBuiltinRuntimes(context.Background())
	if len(runtimes) != 0 {
		t.Fatalf("registered %v, want none: enforcement on cannot launch antigravity", runtimes)
	}
	if _, ok := unavailable["antigravity"]; ok {
		t.Errorf("verdict is deterministic config, not a transient probe failure: %v", unavailable)
	}
	verdict, ok := demotable["antigravity"]
	if !ok {
		t.Fatalf("antigravity was not demoted on the first sighting: %v", demotable)
	}
	if !strings.Contains(verdict.reason, "sandbox") || !strings.Contains(verdict.reason, "antigravity") {
		t.Errorf("reason does not name the sandbox/provider conflict: %q", verdict.reason)
	}
	if got := d.skippedAgentsSnapshot()["antigravity"]; got == "" {
		t.Errorf("/health skipped_agents has no reason for antigravity")
	}
}

func TestDetectBuiltinRuntimes_SandboxOffKeepsUnsupportedProvider(t *testing.T) {
	d := freshDaemon("")
	d.cfg.SandboxMode = sandbox.ModeOff
	if got := d.sandboxUnsupportedProviderReason("antigravity"); got != "" {
		t.Errorf("enforcement off must not reject antigravity, got %q", got)
	}
	d.cfg.SandboxMode = sandbox.ModeOn
	for _, ok := range []string{"claude", "codex"} {
		if got := d.sandboxUnsupportedProviderReason(ok); got != "" {
			t.Errorf("%s must stay supported under enforcement on, got %q", ok, got)
		}
	}
}
