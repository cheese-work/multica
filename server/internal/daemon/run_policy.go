package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// resolvedRunSandboxPolicy is frozen once per claimed task before any
// foreground, background, or script branch runs.
type resolvedRunSandboxPolicy struct {
	Mode                sandbox.Mode
	RuntimeID           string
	WorkspaceID         string
	ProfileID           string
	SelectedProfile     bool
	RestrictedEnv       bool
	AllowWarmPool       bool
	AllowSessionResume  bool
	Launcher            runLauncher
	Isolated            bool
	BrokerSnapshot      protocol.DaemonSandboxState
	ServerAckedScoped   bool
	ContainmentConflict bool
}

func effectiveDaemonSandboxMode(mode sandbox.Mode) sandbox.Mode {
	if mode == "" {
		return sandbox.ModeOff
	}
	return mode
}

func parseProfileSandboxMode(raw string) (sandbox.Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(sandbox.ModeAudit):
		return sandbox.ModeAudit, nil
	case string(sandbox.ModeOn):
		return sandbox.ModeOn, nil
	default:
		return "", fmt.Errorf("sandbox: invalid per-profile sandbox mode %q (want audit or on)", raw)
	}
}

func isSandboxSupportedProvider(provider string) bool {
	return provider == "claude" || provider == "codex"
}

// sandboxUnsupportedProviderReason returns why a built-in provider cannot run
// under the daemon's sandbox mode, or "" when it can. Only enforcement on
// refuses a provider (see requireSandboxLaunch); off and audit launch anything.
func (d *Daemon) sandboxUnsupportedProviderReason(provider string) string {
	if d.cfg.SandboxMode != sandbox.ModeOn || isSandboxSupportedProvider(provider) {
		return ""
	}
	return fmt.Sprintf("sandbox enforcement is on and supports only claude and codex runs; provider %q cannot launch, so its runtime is not registered", provider)
}

func requiresEnforcedLauncher(cfg Config) bool {
	if cfg.SandboxMode == sandbox.ModeOn {
		return true
	}
	for _, rawMode := range cfg.RuntimeProfileSandboxModes {
		if strings.EqualFold(strings.TrimSpace(rawMode), string(sandbox.ModeOn)) {
			return true
		}
	}
	return false
}

func (d *Daemon) launcherSelfCheckOK(ctx context.Context) bool {
	return d.launcher != nil && d.launcher.SelfCheck(ctx) == nil
}

func (d *Daemon) runtimeSandboxStateForProfile(profileID, provider string, launcherIsolated bool) protocol.DaemonSandboxState {
	rawMode, selected := d.cfg.RuntimeProfileSandboxModes[profileID]
	if !selected {
		return d.sandboxState
	}
	mode, err := parseProfileSandboxMode(rawMode)
	if err != nil {
		return daemonSandboxStateForMode(sandbox.ModeOff, d.cfg, false)
	}
	if mode == sandbox.ModeOn && (d.cfg.Containment || !isSandboxSupportedProvider(provider)) {
		return daemonSandboxStateForMode(sandbox.ModeOff, d.cfg, false)
	}
	return daemonSandboxStateForMode(mode, d.cfg, launcherIsolated)
}

func decodeRuntimeSandboxMetadata(raw json.RawMessage) (protocol.DaemonSandboxState, bool) {
	if len(raw) == 0 {
		return protocol.DaemonSandboxState{}, false
	}
	var meta struct {
		DaemonSandbox *protocol.DaemonSandboxState `json:"daemon_sandbox"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil || meta.DaemonSandbox == nil {
		return protocol.DaemonSandboxState{}, false
	}
	return *meta.DaemonSandbox, true
}

func sandboxSnapshotsEqual(a, b protocol.DaemonSandboxState) bool {
	if a.Mode != b.Mode || a.Isolated != b.Isolated || a.Broker != b.Broker {
		return false
	}
	if len(a.UnsandboxedPaths) != len(b.UnsandboxedPaths) {
		return false
	}
	for i := range a.UnsandboxedPaths {
		if a.UnsandboxedPaths[i] != b.UnsandboxedPaths[i] {
			return false
		}
	}
	return true
}

func (d *Daemon) selectedRuntimeReadyLocked(rt Runtime, ws *workspaceState, launcherOK bool) bool {
	if rt.ProfileID == "" {
		return true
	}
	rawMode, selected := d.cfg.RuntimeProfileSandboxModes[rt.ProfileID]
	if !selected {
		return true
	}
	mode, err := parseProfileSandboxMode(rawMode)
	if err != nil {
		return false
	}
	if ws == nil || !ws.scopedSandboxAck {
		return false
	}
	if rt.Status != "" && rt.Status != "online" {
		return false
	}
	snap, ok := decodeRuntimeSandboxMetadata(rt.Metadata)
	if !ok {
		return false
	}
	if mode == sandbox.ModeOn {
		if d.cfg.Containment || !isSandboxSupportedProvider(rt.Provider) {
			return false
		}
		if !launcherOK {
			return false
		}
		expected := daemonSandboxStateForMode(sandbox.ModeOn, d.cfg, true)
		if !sandboxSnapshotsEqual(snap, expected) {
			return false
		}
		if snap.Mode != "on" || !snap.Isolated || len(snap.UnsandboxedPaths) > 0 {
			return false
		}
		if d.cfg.Broker != nil && snap.Broker != "ready" {
			return false
		}
		return true
	}
	expected := daemonSandboxStateForMode(sandbox.ModeAudit, d.cfg, false)
	return sandboxSnapshotsEqual(snap, expected)
}

// claimableRuntimeIDs returns tracked runtime IDs eligible for claiming tasks.
// Selected scoped runtimes stay unclaimable until the server acknowledges the
// scoped contract and stores a matching safe sandbox snapshot.
func (d *Daemon) claimableRuntimeIDs() []string {
	launcherOK := false
	if requiresEnforcedLauncher(d.cfg) {
		launcherOK = d.launcherSelfCheckOK(context.Background())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.cfg.RuntimeProfileSandboxModes) == 0 {
		ids := make([]string, 0, len(d.runtimeIndex))
		for id := range d.runtimeIndex {
			ids = append(ids, id)
		}
		return ids
	}
	wsByRuntime := make(map[string]*workspaceState, len(d.runtimeIndex))
	for _, ws := range d.workspaces {
		for _, rid := range ws.runtimeIDs {
			wsByRuntime[rid] = ws
		}
	}
	ids := make([]string, 0, len(d.runtimeIndex))
	for id, rt := range d.runtimeIndex {
		ws := wsByRuntime[id]
		if ws == nil && rt.WorkspaceID != "" {
			ws = d.workspaces[rt.WorkspaceID]
		}
		if !d.selectedRuntimeReadyLocked(rt, ws, launcherOK) {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

func (d *Daemon) resolveRunSandboxPolicy(ctx context.Context, task Task, provider string) (resolvedRunSandboxPolicy, error) {
	d.mu.Lock()
	rt, tracked := d.runtimeIndex[task.RuntimeID]
	runtimeCount := len(d.runtimeIndex)
	ws := d.workspaces[task.WorkspaceID]
	if ws == nil && tracked && rt.WorkspaceID != "" {
		ws = d.workspaces[rt.WorkspaceID]
	}
	d.mu.Unlock()

	if !tracked && (len(d.cfg.RuntimeProfileSandboxModes) > 0 || (runtimeCount > 0 && task.RuntimeID != "")) {
		return resolvedRunSandboxPolicy{}, fmt.Errorf("sandbox: unknown runtime identity %q", task.RuntimeID)
	}
	if tracked {
		if rt.WorkspaceID != "" && task.WorkspaceID != "" && rt.WorkspaceID != task.WorkspaceID {
			return resolvedRunSandboxPolicy{}, fmt.Errorf("sandbox: runtime %q belongs to workspace %q, not %q", task.RuntimeID, rt.WorkspaceID, task.WorkspaceID)
		}
		if rt.Provider != "" && provider != "" && task.Script == nil && rt.Provider != provider {
			return resolvedRunSandboxPolicy{}, fmt.Errorf("sandbox: runtime %q provider %q does not match task provider %q", task.RuntimeID, rt.Provider, provider)
		}
	}

	mode := effectiveDaemonSandboxMode(d.cfg.SandboxMode)
	selectedProfile := false
	profileID := ""
	if tracked {
		profileID = rt.ProfileID
		if rt.ProfileID != "" {
			if rawMode, ok := d.cfg.RuntimeProfileSandboxModes[rt.ProfileID]; ok {
				parsed, err := parseProfileSandboxMode(rawMode)
				if err != nil {
					return resolvedRunSandboxPolicy{}, err
				}
				mode = parsed
				selectedProfile = true
			}
		}
	}

	policy := resolvedRunSandboxPolicy{
		Mode:               mode,
		RuntimeID:          task.RuntimeID,
		WorkspaceID:        task.WorkspaceID,
		ProfileID:          profileID,
		SelectedProfile:    selectedProfile,
		RestrictedEnv:      mode == sandbox.ModeOn,
		AllowWarmPool:      !(selectedProfile && mode != sandbox.ModeOff),
		AllowSessionResume: !(selectedProfile && mode != sandbox.ModeOff),
		Launcher:           d.launcher,
		ServerAckedScoped:  ws != nil && ws.scopedSandboxAck,
	}

	if d.cfg.Containment && mode == sandbox.ModeOn {
		policy.ContainmentConflict = true
		return policy, errors.New("sandbox: containment cannot be combined with sandbox mode on (one launch hook per run)")
	}

	if mode == sandbox.ModeOn {
		if task.Script == nil && !isSandboxSupportedProvider(provider) {
			return policy, fmt.Errorf("%w (provider %q)", errSandboxProviderUnsupported, provider)
		}
		if d.launcher == nil {
			return policy, fmt.Errorf("%w: no launcher", sandbox.ErrSelfCheck)
		}
		if err := d.launcher.SelfCheck(ctx); err != nil {
			return policy, err
		}
		policy.Isolated = true
	}

	if selectedProfile {
		if !policy.ServerAckedScoped {
			return policy, fmt.Errorf("sandbox: server did not acknowledge scoped sandbox contract for runtime %q", task.RuntimeID)
		}
		if tracked && rt.Status != "" && rt.Status != "online" {
			return policy, fmt.Errorf("sandbox: selected runtime %q status is %q, want online", task.RuntimeID, rt.Status)
		}
		snap, ok := decodeRuntimeSandboxMetadata(rt.Metadata)
		if !ok {
			return policy, fmt.Errorf("sandbox: selected runtime %q has missing or invalid daemon_sandbox metadata", task.RuntimeID)
		}
		expected := daemonSandboxStateForMode(mode, d.cfg, policy.Isolated)
		if !sandboxSnapshotsEqual(snap, expected) {
			return policy, fmt.Errorf("sandbox: selected runtime %q registered snapshot %+v does not match required policy %+v", task.RuntimeID, snap, expected)
		}
		if mode == sandbox.ModeOn && d.cfg.Broker != nil && snap.Broker != "ready" {
			return policy, fmt.Errorf("sandbox: selected runtime %q broker is %q, want ready", task.RuntimeID, snap.Broker)
		}
		policy.BrokerSnapshot = snap
	} else if d.sandboxState.Mode != "" {
		policy.BrokerSnapshot = d.sandboxState
	} else {
		policy.BrokerSnapshot = daemonSandboxStateForMode(mode, d.cfg, policy.Isolated)
	}

	return policy, nil
}

// sanitizeCustomEnvForMode drops reserved sandbox/broker/proxy keys from
// agent custom_env under sandbox enforcement on so task config cannot weaken
// policy or replace broker credentials.
func sanitizeCustomEnvForMode(mode sandbox.Mode, customEnv map[string]string) map[string]string {
	if len(customEnv) == 0 || mode != sandbox.ModeOn {
		return customEnv
	}
	out := make(map[string]string, len(customEnv))
	for k, v := range customEnv {
		if isSandboxPolicyReservedEnvKey(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func isSandboxPolicyReservedEnvKey(key string) bool {
	switch strings.ToUpper(strings.TrimSpace(key)) {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"IS_SANDBOX", "CLAUDE_CONFIG_DIR":
		return true
	}
	return false
}
