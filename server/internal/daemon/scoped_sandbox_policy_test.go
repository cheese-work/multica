package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/internal/githubrepo"
	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestParseContainmentMode_RefusesPerProfileOn(t *testing.T) {
	t.Parallel()
	if _, err := parseContainmentMode("on", sandbox.ModeOff, map[string]string{"prof-1": "on"}); err == nil {
		t.Fatal("expected parseContainmentMode to refuse containment=on with per-profile mode=on")
	}
	got, err := parseContainmentMode("on", sandbox.ModeOff, map[string]string{"prof-1": "audit"})
	if err != nil || !got {
		t.Fatalf("parseContainmentMode(on, off, audit) = %v, %v; want true, nil", got, err)
	}
}

func TestDaemonSandboxStateForMode_MixedIsolationDoesNotLeakToNative(t *testing.T) {
	t.Parallel()
	cfg := Config{
		SandboxMode: sandbox.ModeOff,
		Broker:      &BrokerConfig{TokenSource: "server", RepoIDs: map[string]int64{"o/r": 42}},
		RuntimeProfileSandboxModes: map[string]string{
			"prof-claude": "on",
			"prof-audit":  "audit",
		},
	}
	if !requiresEnforcedLauncher(cfg) {
		t.Fatal("requiresEnforcedLauncher must be true when any profile requires on")
	}
	native := daemonSandboxStateForMode(sandbox.ModeOff, cfg, true)
	if native.Mode != "off" || native.Isolated || native.Broker != "off" || len(native.UnsandboxedPaths) != 0 {
		t.Fatalf("native snapshot leaked isolation: %+v", native)
	}
	audit := daemonSandboxStateForMode(sandbox.ModeAudit, cfg, true)
	if audit.Mode != "audit" || audit.Isolated || audit.Broker != "off" || len(audit.UnsandboxedPaths) != 0 {
		t.Fatalf("audit snapshot leaked isolation: %+v", audit)
	}
	selected := daemonSandboxStateForMode(sandbox.ModeOn, cfg, true)
	if selected.Mode != "on" || !selected.Isolated || selected.Broker != "ready" || len(selected.UnsandboxedPaths) != 0 {
		t.Fatalf("selected snapshot = %+v, want on/isolated/ready/[]", selected)
	}
}

func TestResolveRunSandboxPolicy_MixedConcurrentEnvAndContainmentConflict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script agent fixture is POSIX-only")
	}
	const sentinelVar = "HARMLESS_TEST_SENTINEL"
	t.Setenv(sentinelVar, "harmless-inherited-value")
	t.Setenv(githubrepo.AdminTokensEnv, `{"cheese-work":"secret-admin"}`)

	// Ensure process-global SetRestrictedEnv starts false and is never toggled.
	agent.SetRestrictedEnv(false)

	dir := t.TempDir()
	fakeClaude := filepath.Join(dir, "claude")
	script := `#!/bin/sh
case "$*" in *--version*) echo 2.1.200; exit 0;; esac
IFS= read -r _
sentinel="unset"
if [ -n "${HARMLESS_TEST_SENTINEL+x}" ]; then sentinel="set"; fi
admin="unset"
if [ -n "${MULTICA_GITHUB_ADMIN_TOKENS+x}" ]; then admin="set"; fi
gh="unset"
if [ -n "${GH_TOKEN+x}" ]; then gh="$GH_TOKEN"; fi
proxy="unset"
if [ -n "${HTTPS_PROXY+x}" ]; then proxy="$HTTPS_PROXY"; fi
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"sentinel=%s admin=%s gh=%s proxy=%s home=%s"}\n' "$sentinel" "$admin" "$gh" "$proxy" "$HOME"
`
	writeTestExecutable(t, fakeClaude, []byte(script))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	selectedSnap := protocol.DaemonSandboxState{
		Mode: "on", Isolated: true, Broker: "unconfigured", UnsandboxedPaths: []string{},
	}
	selectedMeta, _ := json.Marshal(map[string]any{"daemon_sandbox": selectedSnap})
	nativeMeta, _ := json.Marshal(map[string]any{
		"daemon_sandbox": protocol.DaemonSandboxState{Mode: "off", Isolated: false, Broker: "off", UnsandboxedPaths: []string{}},
	})

	d := New(Config{
		DaemonID:       "daemon-mixed",
		WorkspacesRoot: t.TempDir(),
		AgentTimeout:   15 * time.Second,
		ServerBaseURL:  srv.URL,
		HealthPort:     unusedLocalPort(t),
		SandboxMode:    sandbox.ModeOff,
		Agents:         map[string]AgentEntry{"claude": {Path: fakeClaude}},
		RuntimeProfileSandboxModes: map[string]string{
			"prof-on": "on",
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if d.launcher == nil {
		t.Fatal("New must instantiate enforced launcher when a profile requires on")
	}
	// Replace launcher with a recordingLauncher so test works without bwrap privileges
	// while still verifying real child env construction, HOME, and policy binding.
	rec := &recordingLauncher{}
	d.launcher = rec
	d.executionEnvironmentCommand = nil
	d.workspaces["ws-1"] = &workspaceState{
		workspaceID:      "ws-1",
		runtimeIDs:       []string{"rt-on", "rt-native"},
		scopedSandboxAck: true,
	}
	d.runtimeIndex["rt-on"] = Runtime{
		ID: "rt-on", WorkspaceID: "ws-1", Provider: "claude", Status: "online",
		ProfileID: "prof-on", Metadata: selectedMeta,
	}
	d.runtimeIndex["rt-native"] = Runtime{
		ID: "rt-native", WorkspaceID: "ws-1", Provider: "claude", Status: "online",
		Metadata: nativeMeta,
	}
	d.recordProfileLaunch("prof-on", fakeClaude, "2.1.200", nil)

	// Run selected 'on' task and native 'off' task concurrently under -race.
	var wg sync.WaitGroup
	var onRes, offRes TaskResult
	var onErr, offErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		task := Task{
			ID: "task-on", WorkspaceID: "ws-1", RuntimeID: "rt-on", IssueID: "issue-on",
			AgentID: "ag-on", AuthToken: "mat_on",
			Agent: &AgentData{
				ID: "ag-on", Name: "on-agent",
				CustomEnv: map[string]string{
					"HOME":                  "/evil/home",
					"MULTICA_SANDBOX_MODE":  "off",
					"MULTICA_BROKER_SOCKET": "/evil/sock",
					"GH_TOKEN":              "evil-gh-token",
					"HTTPS_PROXY":           "http://evil.proxy:9999",
				},
			},
		}
		onRes, onErr = d.runTask(context.Background(), task, "claude", 0, quietLog())
	}()
	go func() {
		defer wg.Done()
		task := Task{
			ID: "task-off", WorkspaceID: "ws-1", RuntimeID: "rt-native", IssueID: "issue-off",
			AgentID: "ag-off", AuthToken: "mat_off",
			Agent: &AgentData{ID: "ag-off", Name: "off-agent"},
		}
		offRes, offErr = d.runTask(context.Background(), task, "claude", 1, quietLog())
	}()
	wg.Wait()

	if onErr != nil || onRes.Status != "completed" {
		t.Fatalf("selected on run failed: res=%+v err=%v", onRes, onErr)
	}
	if offErr != nil || offRes.Status != "completed" {
		t.Fatalf("native off run failed: res=%+v err=%v", offRes, offErr)
	}
	if !strings.Contains(onRes.Comment, "sentinel=unset") {
		t.Fatalf("selected child inherited sentinel: %q", onRes.Comment)
	}
	if !strings.Contains(onRes.Comment, "gh=unset") || !strings.Contains(onRes.Comment, "proxy=unset") || strings.Contains(onRes.Comment, "/evil/home") {
		t.Fatalf("custom_env weakened policy or injected reserved creds: %q", onRes.Comment)
	}
	if !strings.Contains(offRes.Comment, "sentinel=set") || !strings.Contains(offRes.Comment, "admin=unset") {
		t.Fatalf("native child env broken (sentinel should be set, admin token filtered): %q", offRes.Comment)
	}
	if rec.wraps() == 0 {
		t.Fatal("selected on run did not invoke enforced launcher")
	}

	// Wrong identity checks: wrong workspace, wrong provider, unknown runtime.
	if _, err := d.resolveRunSandboxPolicy(context.Background(), Task{
		ID: "t-ws", WorkspaceID: "ws-other", RuntimeID: "rt-on",
	}, "claude"); err == nil {
		t.Fatal("expected error for wrong workspace identity")
	}
	if _, err := d.resolveRunSandboxPolicy(context.Background(), Task{
		ID: "t-prov", WorkspaceID: "ws-1", RuntimeID: "rt-on",
	}, "codex"); err == nil {
		t.Fatal("expected error for wrong provider identity")
	}
	if _, err := d.resolveRunSandboxPolicy(context.Background(), Task{
		ID: "t-unk", WorkspaceID: "ws-1", RuntimeID: "rt-unknown",
	}, "claude"); err == nil {
		t.Fatal("expected error for unknown runtime identity")
	}

	// Containment conflict fails closed.
	d.cfg.Containment = true
	if _, err := d.resolveRunSandboxPolicy(context.Background(), Task{
		ID: "t-cont", WorkspaceID: "ws-1", RuntimeID: "rt-on",
	}, "claude"); err == nil {
		t.Fatal("expected error when containment conflicts with per-profile on")
	}
}

func TestRunTask_ScopedStartFreshRefusesWarmPoolAndUnackedServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	fakeClaude := filepath.Join(dir, "claude")
	script := `#!/bin/sh
case "$*" in *--version*) echo 2.1.200; exit 0;; esac
for a in "$@"; do
  if [ "$a" = "--resume" ]; then echo "UNEXPECTED_RESUME" >&2; exit 2; fi
done
IFS= read -r _
printf '%s\n' '{"type":"system","session_id":"s-fresh"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"s-fresh","result":"fresh-ok"}'
`
	writeTestExecutable(t, fakeClaude, []byte(script))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	snapOn := protocol.DaemonSandboxState{
		Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{},
	}
	metaOn, _ := json.Marshal(map[string]any{"daemon_sandbox": snapOn})
	metaOff, _ := json.Marshal(map[string]any{
		"daemon_sandbox": protocol.DaemonSandboxState{Mode: "off", Isolated: false, Broker: "off", UnsandboxedPaths: []string{}},
	})

	d := New(Config{
		DaemonID:       "daemon-fresh",
		WorkspacesRoot: t.TempDir(),
		AgentTimeout:   15 * time.Second,
		ServerBaseURL:  srv.URL,
		HealthPort:     unusedLocalPort(t),
		SandboxMode:    sandbox.ModeOff,
		Broker:         &BrokerConfig{TokenSource: "server", RepoIDs: map[string]int64{"o/r": 42}},
		Agents:         map[string]AgentEntry{"claude": {Path: fakeClaude}},
		RuntimeProfileSandboxModes: map[string]string{
			"prof-on": "on",
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.launcher = &recordingLauncher{}
	d.executionEnvironmentCommand = nil
	d.warmPool = agent.NewWarmSessionPool(agent.WarmSessionPoolConfig{Logger: quietLog()})
	t.Cleanup(func() { d.warmPool.Close() })
	d.workspaces["ws-1"] = &workspaceState{
		workspaceID:      "ws-1",
		runtimeIDs:       []string{"rt-on", "rt-native"},
		scopedSandboxAck: true,
	}
	d.runtimeIndex["rt-on"] = Runtime{
		ID: "rt-on", WorkspaceID: "ws-1", Provider: "claude", Status: "online",
		ProfileID: "prof-on", Metadata: metaOn,
	}
	d.runtimeIndex["rt-native"] = Runtime{
		ID: "rt-native", WorkspaceID: "ws-1", Provider: "claude", Status: "online",
		Metadata: metaOff,
	}
	d.recordProfileLaunch("prof-on", fakeClaude, "2.1.200", nil)

	// Verify policy freezes AllowWarmPool=false, gates session resume behind a runtime binding (CHE-12814), and captures per-runtime BrokerSnapshot (not d.sandboxState!).
	policy, err := d.resolveRunSandboxPolicy(context.Background(), Task{
		ID: "t-1", WorkspaceID: "ws-1", RuntimeID: "rt-on",
	}, "claude")
	if err != nil {
		t.Fatalf("resolveRunSandboxPolicy: %v", err)
	}
	if policy.AllowWarmPool {
		t.Fatalf("scoped run must disallow warm pool: %+v", policy)
	}
	if !policy.AllowSessionResume || policy.ScopedResume == nil ||
		policy.ScopedResume.RuntimeID != "rt-on" || policy.ScopedResume.ProfileID != "prof-on" ||
		policy.ScopedResume.Mode != "on" || policy.ScopedResume.Provider != "claude" {
		t.Fatalf("scoped run must resume only behind a runtime/profile binding: %+v", policy)
	}
	if policy.BrokerSnapshot.Mode != "on" || !policy.BrokerSnapshot.Isolated || policy.BrokerSnapshot.Broker != "ready" {
		t.Fatalf("BrokerSnapshot = %+v, want on/isolated/ready", policy.BrokerSnapshot)
	}
	tokSrc, ok := d.brokerTokenSourceForPolicy(Task{ID: "t-1", RemoteMCPDaemonToken: "mdt"}, policy).(*serverTokenSource)
	if !ok || tokSrc.daemonSandbox.Mode != "on" || tokSrc.daemonSandbox.Broker != "ready" {
		t.Fatalf("brokerTokenSource captured wrong snapshot: %+v (d.sandboxState=%+v)", tokSrc, d.sandboxState)
	}

	// Incompatible resume is refused/dropped and run starts fresh without --resume or warm pool.
	priorDir := filepath.Join(d.cfg.WorkspacesRoot, "ws-1", "prior", "workdir")
	if err := os.MkdirAll(priorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	task := Task{
		ID: "t-resume", WorkspaceID: "ws-1", RuntimeID: "rt-on", IssueID: "issue-1",
		AgentID: "ag-1", AuthToken: "mat_1", PriorSessionID: "ses-native", PriorWorkDir: priorDir,
		Agent: &AgentData{ID: "ag-1", Name: "a"},
	}
	res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
	if err != nil || res.Status != "completed" || res.Comment != "fresh-ok" {
		t.Fatalf("scoped task with prior session failed: res=%+v err=%v", res, err)
	}
	if res.WorkDir == priorDir {
		t.Fatalf("scoped run reused priorWorkDir %q instead of starting fresh", priorDir)
	}

	// Unacked server (C3 skewed upgrade) disables readiness and claimability for selected runtime, keeping native unaffected.
	d.workspaces["ws-1"].scopedSandboxAck = false
	claimable := d.claimableRuntimeIDs()
	for _, id := range claimable {
		if id == "rt-on" {
			t.Fatalf("unacked server must omit selected runtime rt-on from claimableRuntimeIDs: %v", claimable)
		}
	}
	foundNative := false
	for _, id := range claimable {
		if id == "rt-native" {
			foundNative = true
		}
	}
	if !foundNative {
		t.Fatalf("native runtime rt-native must remain claimable when server lacks scoped_sandbox_ack: %v", claimable)
	}
	if _, err := d.runTask(context.Background(), Task{
		ID: "t-unacked", WorkspaceID: "ws-1", RuntimeID: "rt-on", IssueID: "issue-1",
		AgentID: "ag-1", AuthToken: "mat_1", Agent: &AgentData{ID: "ag-1", Name: "a"},
	}, "claude", 0, quietLog()); err == nil {
		t.Fatal("expected runTask refusal when server did not acknowledge scoped sandbox")
	}

	// Unsafe / downgraded metadata on acked server also disables readiness.
	d.workspaces["ws-1"].scopedSandboxAck = true
	metaUnsafe, _ := json.Marshal(map[string]any{
		"daemon_sandbox": protocol.DaemonSandboxState{Mode: "off", Isolated: false, Broker: "off", UnsandboxedPaths: []string{}},
	})
	d.runtimeIndex["rt-on"] = Runtime{
		ID: "rt-on", WorkspaceID: "ws-1", Provider: "claude", Status: "online",
		ProfileID: "prof-on", Metadata: metaUnsafe,
	}
	for _, id := range d.claimableRuntimeIDs() {
		if id == "rt-on" {
			t.Fatal("downgraded metadata must omit selected runtime rt-on from claimableRuntimeIDs")
		}
	}
	if _, err := d.resolveRunSandboxPolicy(context.Background(), Task{
		ID: "t-downgraded", WorkspaceID: "ws-1", RuntimeID: "rt-on",
	}, "claude"); err == nil {
		t.Fatal("expected policy refusal on downgraded/cleared metadata")
	}
}

func TestRunTask_ScopedAllLaunchPathsAndCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	profileDir := t.TempDir()
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	redirectHome := t.TempDir()
	t.Setenv("HOME", redirectHome)

	// Script allowlist under profileDir/scripts/hello.json
	scriptsDir := filepath.Join(redirectHome, ".multica", "scripts")
	if err := os.MkdirAll(scriptsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	scriptBin := filepath.Join(t.TempDir(), "hello.sh")
	writeTestExecutable(t, scriptBin, []byte("#!/bin/sh\necho script-ok\n"))
	entryRaw, _ := json.Marshal(map[string]any{"executable": scriptBin, "arg_patterns": []string{}})
	if err := os.WriteFile(filepath.Join(scriptsDir, "hello.json"), entryRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = profileDir

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	snapOn := protocol.DaemonSandboxState{
		Mode: "on", Isolated: true, Broker: "unconfigured", UnsandboxedPaths: []string{},
	}
	metaOn, _ := json.Marshal(map[string]any{"daemon_sandbox": snapOn})
	rec := &recordingLauncher{}
	d := New(Config{
		DaemonID:       "daemon-paths",
		WorkspacesRoot: t.TempDir(),
		AgentTimeout:   15 * time.Second,
		ServerBaseURL:  srv.URL,
		HealthPort:     unusedLocalPort(t),
		SandboxMode:    sandbox.ModeOff,
		RuntimeProfileSandboxModes: map[string]string{
			"prof-on": "on",
		},
	}, quietLog())
	d.launcher = rec
	d.executionEnvironmentCommand = nil
	d.workspaces["ws-1"] = &workspaceState{
		workspaceID:      "ws-1",
		runtimeIDs:       []string{"rt-on"},
		scopedSandboxAck: true,
	}
	d.runtimeIndex["rt-on"] = Runtime{
		ID: "rt-on", WorkspaceID: "ws-1", Provider: "claude", Status: "online",
		ProfileID: "prof-on", Metadata: metaOn,
	}
	d.recordProfileLaunch("prof-on", "/bin/true", "1.0", nil)

	// Background task on custom profile is safely refused.
	if _, err := d.runTask(context.Background(), Task{
		ID: "t-bg", WorkspaceID: "ws-1", RuntimeID: "rt-on", AgentID: "ag-1", AuthToken: "mat_1",
		BackgroundJob: "dm_title", Agent: &AgentData{ID: "ag-1", Name: "a"},
	}, "claude", 0, quietLog()); err == nil {
		t.Fatal("expected background job on custom profile to be refused")
	}

	// Script task on selected 'on' runtime uses enforced launcher from policy.
	res, err := d.runTask(context.Background(), Task{
		ID: "t-script", WorkspaceID: "ws-1", RuntimeID: "rt-on", AgentID: "ag-1", AuthToken: "mat_1",
		Script: &TaskScript{Name: "hello"}, Agent: &AgentData{ID: "ag-1", Name: "a"},
	}, "claude", 0, quietLog())
	if err != nil || res.Status != "completed" || !strings.Contains(res.Comment, "script-ok") {
		t.Fatalf("script task under scoped on policy: res=%+v err=%v", res, err)
	}
	if rec.wraps() == 0 {
		t.Fatal("script task under scoped on policy did not wrap via enforced launcher")
	}

	// Cancellation test: cancelled context terminates cleanly without hanging.
	slowBin := filepath.Join(t.TempDir(), "slow.sh")
	writeTestExecutable(t, slowBin, []byte("#!/bin/sh\nsleep 30\n"))
	slowRaw, _ := json.Marshal(map[string]any{"executable": slowBin, "arg_patterns": []string{}})
	if err := os.WriteFile(filepath.Join(scriptsDir, "slow.json"), slowRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	cancelRes, cancelErr := d.runTask(ctx, Task{
		ID: "t-cancel", WorkspaceID: "ws-1", RuntimeID: "rt-on", AgentID: "ag-1", AuthToken: "mat_1",
		Script: &TaskScript{Name: "slow"}, Agent: &AgentData{ID: "ag-1", Name: "a"},
	}, "claude", 0, quietLog())
	if cancelErr == nil && cancelRes.Status != "cancelled" && cancelRes.Status != "blocked" {
		t.Fatalf("expected cancellation/timeout outcome, got res=%+v err=%v", cancelRes, cancelErr)
	}
	var _ = errors.Is // keep import used if needed
	var _ = exec.ErrNotFound
}

func TestRegisterRuntimesForWorkspaceBatch_EmitsPerRuntimeSnapshotsAndTracksAck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	dir := t.TempDir()
	fakeClaude := filepath.Join(dir, "claude")
	writeTestExecutable(t, fakeClaude, []byte("#!/bin/sh\ncase \"$*\" in *--version*) echo 2.1.318; exit 0;; esac\nexit 0\n"))
	fakeOpenCode := filepath.Join(dir, "opencode")
	writeTestExecutable(t, fakeOpenCode, []byte("#!/bin/sh\ncase \"$*\" in *--version*) echo 1.18.35; exit 0;; esac\nexit 0\n"))

	var gotReq struct {
		DaemonSandbox  protocol.DaemonSandboxState `json:"daemon_sandbox"`
		FailedProfiles []map[string]string         `json:"failed_profiles"`
		Runtimes       []struct {
			Name          string                      `json:"name"`
			Type          string                      `json:"type"`
			ProfileID     string                      `json:"profile_id"`
			DaemonSandbox protocol.DaemonSandboxState `json:"daemon_sandbox"`
		} `json:"runtimes"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/workspaces/ws-1/runtime-profiles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runtime_profiles": []RuntimeProfile{
					{ID: "prof-claude-on", DisplayName: "Claude Sandboxed", ProtocolFamily: "claude", CommandName: "claude", Enabled: true},
					{ID: "prof-opencode-bad", DisplayName: "Opencode Bad", ProtocolFamily: "opencode", CommandName: "opencode", Enabled: true},
				},
			})
		case "/api/daemon/register":
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				t.Fatalf("decode register body: %v", err)
			}
			metaOff, _ := json.Marshal(map[string]any{"daemon_sandbox": gotReq.DaemonSandbox})
			metaOn, _ := json.Marshal(map[string]any{
				"daemon_sandbox": protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}},
			})
			_ = json.NewEncoder(w).Encode(RegisterResponse{
				ScopedSandboxAck: true,
				Runtimes: []Runtime{
					{ID: "rt-builtin-claude", WorkspaceID: "ws-1", Provider: "claude", Status: "online", Metadata: metaOff},
					{ID: "rt-prof-on", WorkspaceID: "ws-1", Provider: "claude", Status: "online", ProfileID: "prof-claude-on", Metadata: metaOn},
				},
			})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)

	d := New(Config{
		DaemonID:       "daemon-reg",
		WorkspacesRoot: t.TempDir(),
		ServerBaseURL:  srv.URL,
		HealthPort:     unusedLocalPort(t),
		SandboxMode:    sandbox.ModeOff,
		Broker:         &BrokerConfig{TokenSource: "server", RepoIDs: map[string]int64{"o/r": 42}},
		Agents: map[string]AgentEntry{
			"claude":   {Path: fakeClaude, Command: "claude"},
			"opencode": {Path: fakeOpenCode, Command: "opencode"},
		},
		RuntimeProfileSandboxModes: map[string]string{
			"prof-claude-on":    "on",
			"prof-opencode-bad": "on",
		},
	}, quietLog())
	d.launcher = &recordingLauncher{}
	d.executionEnvironmentCommand = nil
	d.workspaces["ws-1"] = newWorkspaceState("ws-1", nil, "", nil, nil)

	t.Setenv("PATH", dir+":/usr/bin:/bin")
	resp, sig, _, err := d.registerRuntimesForWorkspaceLocked(context.Background(), "ws-1")
	if err != nil {
		t.Fatalf("registerRuntimesForWorkspaceLocked: %v", err)
	}
	if _, _, ok := d.applyRegisterResponseInPlace("ws-1", resp, sig, nil); !ok {
		t.Fatal("applyRegisterResponseInPlace returned ok=false")
	}

	if gotReq.DaemonSandbox.Mode != "off" || gotReq.DaemonSandbox.Isolated || gotReq.DaemonSandbox.Broker != "off" {
		t.Fatalf("top-level daemon_sandbox leaked on: %+v", gotReq.DaemonSandbox)
	}
	if len(gotReq.FailedProfiles) != 1 || gotReq.FailedProfiles[0]["profile_id"] != "prof-opencode-bad" {
		t.Fatalf("expected prof-opencode-bad in failed_profiles, got %+v", gotReq.FailedProfiles)
	}
	var sawBuiltin, sawScoped bool
	for _, rt := range gotReq.Runtimes {
		switch rt.ProfileID {
		case "":
			sawBuiltin = true
			if rt.DaemonSandbox.Mode != "off" || rt.DaemonSandbox.Isolated {
				t.Fatalf("builtin runtime %s got non-off snapshot: %+v", rt.Type, rt.DaemonSandbox)
			}
		case "prof-claude-on":
			sawScoped = true
			if rt.DaemonSandbox.Mode != "on" || !rt.DaemonSandbox.Isolated || rt.DaemonSandbox.Broker != "ready" {
				t.Fatalf("scoped runtime got wrong snapshot: %+v", rt.DaemonSandbox)
			}
		}
	}
	if !sawBuiltin || !sawScoped {
		t.Fatalf("missing expected runtimes in register payload: %+v", gotReq.Runtimes)
	}
	if !d.workspaces["ws-1"].scopedSandboxAck {
		t.Fatal("workspaceState.scopedSandboxAck was not recorded")
	}
}
