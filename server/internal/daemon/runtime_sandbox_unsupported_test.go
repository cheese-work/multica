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

// An antigravity runtime that registered while enforcement was off (or before
// the daemon was restarted with it on) must go offline on the next refresh
// round, so routing stops handing it tasks that would be refused instantly.
// The claude runtime beside it stays online, and the reason is visible on
// /health skipped_agents (CHE-12598).
func TestRefreshAgentVersions_SandboxOnTakesOnlineUnsupportedRuntimeOffline(t *testing.T) {
	fx := newBatchFixture(t)
	d := fx.daemon
	agents := map[string]AgentEntry{
		"claude":      {Path: "/fake/claude"},
		"antigravity": {Path: "/fake/antigravity"},
	}
	d.cfg.Agents = agents
	d.cfg.SandboxMode = sandbox.ModeOff
	fx.setWorkspaces(WorkspaceInfo{ID: "ws-1", Name: "one"})
	stubAgentProbe(t, agents)
	if err := d.syncWorkspacesFromAPI(context.Background(), false); err != nil {
		t.Fatalf("syncWorkspacesFromAPI: %v", err)
	}
	if got := registeredProviders(t, d, "ws-1"); len(got) != 2 || got[0] != "antigravity" || got[1] != "claude" {
		t.Fatalf("providers before enforcement = %v, want [antigravity claude]", got)
	}

	d.cfg.SandboxMode = sandbox.ModeOn
	d.refreshAgentVersions(context.Background())

	if got := registeredProviders(t, d, "ws-1"); len(got) != 1 || got[0] != "claude" {
		t.Errorf("providers after enforcement on = %v, want [claude]: antigravity must be taken offline", got)
	}
	if got := fx.deregisteredCount(); got != 1 {
		t.Errorf("deregistered %d runtimes, want 1 (antigravity)", got)
	}
	reason := d.skippedAgentsSnapshot()["antigravity"]
	if !strings.Contains(reason, "sandbox") {
		t.Errorf("skipped_agents reason for antigravity = %q, want a sandbox reason", reason)
	}
	if got := d.skippedAgentsSnapshot()["claude"]; got != "" {
		t.Errorf("claude must stay available, skipped reason = %q", got)
	}
}
