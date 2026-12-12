//go:build linux

package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/internal/githubrepo"
	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// TestScopedSandboxMixedConcurrentRealBwrapIsolationAndCallbacks proves AC 1 & AC 2
// with real Linux bubblewrap (not a mock launcher):
//   - a scoped profile ("on") and a native runtime ("off") run concurrently under -race
//   - selected child gets bwrap PID/mount/net namespaces, restricted HOME, writable worktree,
//     blocked host credentials, blocked outside-worktree reads/writes, blocked direct TCP egress,
//     clamped custom_env, stripped ambient secrets, AND working git, go, and multica callbacks
//   - concurrent native ("off") child runs on the host without leaked isolation or sentinel loss.
func TestScopedSandboxMixedConcurrentRealBwrapIsolationAndCallbacks(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	goBin := "/usr/local/go/bin/go"
	if _, err := os.Stat(goBin); err != nil {
		goBin, err = exec.LookPath("go")
		if err != nil {
			t.Skip("no go toolchain binary")
		}
	}

	l := hostSandbox(t)
	mc := guardMulticaBin(t)
	origResolve, origExe := resolveSelfExecutable, multicaExe
	resolveSelfExecutable = func() (string, error) { return mc, nil }
	multicaExe = func() (string, error) { return mc, nil }
	t.Cleanup(func() { resolveSelfExecutable, multicaExe = origResolve, origExe })

	hostHome := t.TempDir()
	t.Setenv("HOME", hostHome)
	t.Setenv("USERPROFILE", hostHome)
	credSentinel := filepath.Join(hostHome, ".config", "github-apps", "app.pem")
	if err := os.MkdirAll(filepath.Dir(credSentinel), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credSentinel, []byte("placeholder-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.secret")
	if err := os.WriteFile(outsideFile, []byte("outside-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HARMLESS_TEST_SENTINEL", "harmless-inherited-value")
	t.Setenv(githubrepo.AdminTokensEnv, `{"cheese-work":"secret-admin"}`)
	t.Setenv("GH_TOKEN", "ambient-gh-placeholder")
	agent.SetRestrictedEnv(false)
	t.Cleanup(func() { agent.SetRestrictedEnv(false) })

	var directHits int32
	_, _, _, directAddrs := hostTestServer(t, &directHits)
	runEgressAllowLoopback = true
	t.Cleanup(func() { runEgressAllowLoopback = false })

	r := chi.NewRouter()
	r.Get("/api/issues/00000000-0000-0000-0000-000000000001", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"00000000-0000-0000-0000-000000000001","identifier":"CHE-1","title":"scoped callback ok"}`))
	})
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	cert, caPEM := newLocalhostDomainTLS(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(r)
	srv.Listener = ln
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	serverURL := "https://localhost.localdomain:" + port

	toolsDir := t.TempDir()
	if err := os.Symlink(realGit, filepath.Join(toolsDir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", toolsDir+":"+filepath.Dir(goBin)+":/usr/bin:/bin")

	fakeClaude := filepath.Join(t.TempDir(), "claude")
	claudeScript := `#!/bin/sh
case "$*" in *--version*) echo 2.1.200; exit 0;; esac
IFS= read -r _
read -r p1 < /proc/1/comm
sentinel=unset
if [ -n "${HARMLESS_TEST_SENTINEL+x}" ]; then sentinel=set; fi
admin=unset
if [ -n "${MULTICA_GITHUB_ADMIN_TOKENS+x}" ]; then admin=set; fi

if [ "$p1" != "bwrap" ]; then
  printf '%s\n' '{"type":"system","session_id":"s1"}'
  printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pid1=%s sentinel=%s admin=%s home=%s"}\n' \
    "$p1" "$sentinel" "$admin" "$HOME"
  exit 0
fi

home_ok=bad
if [ "$HOME" != "/evil/home" ] && [ "$HOME" != "$HOST_HOME" ] && printf 'ok' > "$HOME/.home-rw" 2>/dev/null; then
  home_ok=ok
fi
workdir_ok=bad
if printf 'ok' > .workdir-rw 2>/dev/null; then workdir_ok=ok; fi
outside_ok=exposed
if [ ! -e "$OUTSIDE_FILE" ] && ! printf 'x' > "${OUTSIDE_DIR}/escape.txt" 2>/dev/null; then
  outside_ok=blocked
fi
cred_ok=exposed
if [ ! -e "$CRED_SENTINEL" ]; then cred_ok=blocked; fi

direct=blocked
command -v nc >/dev/null 2>&1 || direct=probe-missing
for a in $DIRECT_ADDRS; do
  [ "$direct" = probe-missing ] && break
  if nc -z -w 2 "${a%:*}" "${a##*:}" >/dev/null 2>&1; then direct=reachable; fi
done

gh=unset
if [ -n "${GH_TOKEN+x}" ]; then gh=set; fi
proxy_ok=bad
if [ -n "$HTTPS_PROXY" ] && [ "$HTTPS_PROXY" != "http://evil.proxy:9999" ]; then proxy_ok=ok; fi

git_ok=failed
if git init -q repo-cb &&
   git -C repo-cb config user.email test@example.test &&
   git -C repo-cb config user.name test &&
   printf 'hi\n' > repo-cb/a.txt &&
   git -C repo-cb add a.txt &&
   git -C repo-cb commit -qm init &&
   git -C repo-cb rev-parse HEAD >/dev/null 2>&1; then
  git_ok=ok
fi

go_ok=failed
mkdir -p "${TMPDIR}/gocache" "${TMPDIR}/gopath"
printf 'module cb\ngo 1.21\n' > go.mod
printf 'package main\nfunc main(){println("go-cb-ok")}\n' > cb.go
if GOROOT=/usr/local/go GOCACHE="${TMPDIR}/gocache" GOPATH="${TMPDIR}/gopath" GOTOOLCHAIN=local CGO_ENABLED=0 "$GO_BIN" build -o cb-bin ./cb.go 2>/dev/null; then
  if [ "$(./cb-bin 2>&1)" = "go-cb-ok" ]; then go_ok=ok; fi
fi

ca="${TMPDIR}/ca.pem"
printf '%s\n' "$CA_PEM" > "$ca"
multica_ok=failed
if issue_json=$(SSL_CERT_FILE="$ca" "$MULTICA_CLI_PATH" issue get 00000000-0000-0000-0000-000000000001 --output json 2>/dev/null); then
  case "$issue_json" in *'"identifier"'*'CHE-1'*) multica_ok=ok;; esac
fi

printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pid1=%s home=%s workdir=%s outside=%s cred=%s direct=%s sentinel=%s admin=%s gh=%s proxy=%s git=%s go=%s multica=%s"}\n' \
  "$p1" "$home_ok" "$workdir_ok" "$outside_ok" "$cred_ok" "$direct" "$sentinel" "$admin" "$gh" "$proxy_ok" "$git_ok" "$go_ok" "$multica_ok"
`
	writeTestExecutable(t, fakeClaude, []byte(claudeScript))

	selectedMeta, _ := json.Marshal(map[string]any{
		"daemon_sandbox": protocol.DaemonSandboxState{
			Mode: "on", Isolated: true, Broker: "unconfigured", UnsandboxedPaths: []string{},
		},
	})
	nativeMeta, _ := json.Marshal(map[string]any{
		"daemon_sandbox": protocol.DaemonSandboxState{
			Mode: "off", Isolated: false, Broker: "off", UnsandboxedPaths: []string{},
		},
	})

	logger, logBuf := egressTestLog()
	d := New(Config{
		DaemonID:       "daemon-mixed-real",
		WorkspacesRoot: t.TempDir(),
		AgentTimeout:   30 * time.Second,
		ServerBaseURL:  serverURL,
		HealthPort:     unusedLocalPort(t),
		SandboxMode:    sandbox.ModeOff,
		Agents:         map[string]AgentEntry{"claude": {Path: fakeClaude}},
		RuntimeProfileSandboxModes: map[string]string{
			"prof-on": "on",
		},
	}, logger)
	d.client.client = srv.Client()
	d.client.bundleClient = srv.Client()
	d.launcher = l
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

	var wg sync.WaitGroup
	var onRes, offRes TaskResult
	var onErr, offErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		onRes, onErr = d.runTask(context.Background(), Task{
			ID: "task-real-on", WorkspaceID: "ws-1", RuntimeID: "rt-on", IssueID: "issue-on",
			AgentID: "ag-on", AuthToken: "mat_on",
			Agent: &AgentData{
				ID: "ag-on", Name: "on-agent",
				CustomEnv: map[string]string{
					"HOME":                  "/evil/home",
					"MULTICA_SANDBOX_MODE":  "off",
					"MULTICA_BROKER_SOCKET": "/evil/sock",
					"GH_TOKEN":              "evil-gh-token",
					"HTTPS_PROXY":           "http://evil.proxy:9999",
					"HOST_HOME":             hostHome,
					"OUTSIDE_FILE":          outsideFile,
					"OUTSIDE_DIR":           outsideDir,
					"CRED_SENTINEL":         credSentinel,
					"DIRECT_ADDRS":          directAddrs,
					"GO_BIN":                goBin,
					"CA_PEM":                caPEM,
				},
			},
		}, "claude", 0, logger)
	}()
	go func() {
		defer wg.Done()
		offRes, offErr = d.runTask(context.Background(), Task{
			ID: "task-real-off", WorkspaceID: "ws-1", RuntimeID: "rt-native", IssueID: "issue-off",
			AgentID: "ag-off", AuthToken: "mat_off",
			Agent: &AgentData{
				ID: "ag-off", Name: "off-agent",
				CustomEnv: map[string]string{
					"HOST_HOME":     hostHome,
					"OUTSIDE_FILE":  outsideFile,
					"OUTSIDE_DIR":   outsideDir,
					"CRED_SENTINEL": credSentinel,
					"DIRECT_ADDRS":  directAddrs,
					"GO_BIN":        goBin,
					"CA_PEM":        caPEM,
				},
			},
		}, "claude", 1, quietLog())
	}()
	wg.Wait()

	if onErr != nil || onRes.Status != "completed" {
		t.Fatalf("selected on real bwrap run failed: res=%+v err=%v\nlog:\n%s", onRes, onErr, logBuf.String())
	}
	if offErr != nil || offRes.Status != "completed" {
		t.Fatalf("native off run failed: res=%+v err=%v", offRes, offErr)
	}
	t.Logf("scoped on saw: %s", onRes.Comment)
	t.Logf("native off saw: %s", offRes.Comment)

	for _, want := range []string{
		"pid1=bwrap", "home=ok", "workdir=ok", "outside=blocked", "cred=blocked",
		"direct=blocked", "sentinel=unset", "admin=unset", "gh=unset", "proxy=ok",
		"git=ok", "go=ok", "multica=ok",
	} {
		if !strings.Contains(onRes.Comment, want) {
			t.Errorf("scoped on child failed check %q: %q\nlog:\n%s", want, onRes.Comment, logBuf.String())
		}
	}
	if atomic.LoadInt32(&directHits) != 0 {
		t.Errorf("direct TCP test server received %d hits, want 0 from sandbox", atomic.LoadInt32(&directHits))
	}
	if !strings.Contains(logBuf.String(), "host=localhost.localdomain") {
		t.Errorf("egress proxy log missing localhost.localdomain callback:\n%s", logBuf.String())
	}

	if strings.Contains(offRes.Comment, "pid1=bwrap") {
		t.Errorf("native off child unexpectedly ran in bwrap: %q", offRes.Comment)
	}
	if !strings.Contains(offRes.Comment, "sentinel=set") || !strings.Contains(offRes.Comment, "admin=unset") {
		t.Errorf("native off child env broken (sentinel=set, admin=unset): %q", offRes.Comment)
	}
}

// TestScopedSandboxRealBwrapCancelTimeoutAndCleanup proves foreground,
// background, and script execution, cancellation, timeouts, and cleanup in real bwrap.
func TestScopedSandboxRealBwrapCancelTimeoutAndCleanup(t *testing.T) {
	l := hostSandbox(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	profileDir := t.TempDir()
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	redirectHome := t.TempDir()
	t.Setenv("HOME", redirectHome)

	scriptsDir := filepath.Join(redirectHome, ".multica", "scripts")
	if err := os.MkdirAll(scriptsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	okScript := filepath.Join(scriptsDir, "ok.sh")
	writeTestExecutable(t, okScript, []byte("#!/bin/sh\nread -r p1 < /proc/1/comm\necho \"pid1=$p1 script-ok\"\n"))
	okRaw, _ := json.Marshal(map[string]any{"executable": okScript, "arg_patterns": []string{}})
	if err := os.WriteFile(filepath.Join(scriptsDir, "ok.json"), okRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	hangScript := filepath.Join(scriptsDir, "hang.sh")
	writeTestExecutable(t, hangScript, []byte("#!/bin/sh\nsetsid sleep \"$1\" &\nwait\n"))
	hangRaw, _ := json.Marshal(map[string]any{"executable": hangScript, "arg_patterns": []string{"^[0-9]+\\.[0-9]+$"}})
	if err := os.WriteFile(filepath.Join(scriptsDir, "hang.json"), hangRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = profileDir

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	snapOn := protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "unconfigured", UnsandboxedPaths: []string{}}
	metaOn, _ := json.Marshal(map[string]any{"daemon_sandbox": snapOn})

	fakeClaude := filepath.Join(t.TempDir(), "claude")
	claudeScript := `#!/bin/sh
case "$*" in *--version*) echo 2.1.200; exit 0;; esac
if [ -n "$TREE_MARK" ]; then
  setsid sleep "$TREE_MARK" &
  printf '%s\n' '{"type":"system","session_id":"s1"}'
  while :; do sleep 1; done
fi
read -r p1 < /proc/1/comm
IFS= read -r _
tok=unset
if [ -n "${MULTICA_TOKEN+x}" ]; then tok=set; fi
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pid1=%s tok=%s"}\n' "$p1" "$tok"
`
	writeTestExecutable(t, fakeClaude, []byte(claudeScript))

	t.Run("foreground scoped timeout kills tree and cleans up", func(t *testing.T) {
		mark := fmt.Sprintf("41337.%06d", time.Now().UnixNano()%1000000)
		t.Cleanup(func() {
			for _, pid := range marked(mark) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
		d := New(Config{
			DaemonID: "daemon-fg-to", WorkspacesRoot: t.TempDir(),
			AgentTimeout: 400 * time.Millisecond, ServerBaseURL: srv.URL,
			HealthPort: unusedLocalPort(t), SandboxMode: sandbox.ModeOff,
			Agents:                     map[string]AgentEntry{"claude": {Path: fakeClaude}},
			RuntimeProfileSandboxModes: map[string]string{"prof-on": "on"},
		}, quietLog())
		d.launcher = l
		d.executionEnvironmentCommand = nil
		d.workspaces["ws-1"] = &workspaceState{workspaceID: "ws-1", runtimeIDs: []string{"rt-on"}, scopedSandboxAck: true}
		d.runtimeIndex["rt-on"] = Runtime{ID: "rt-on", WorkspaceID: "ws-1", Provider: "claude", Status: "online", ProfileID: "prof-on", Metadata: metaOn}
		d.recordProfileLaunch("prof-on", fakeClaude, "2.1.200", nil)

		res, err := d.runTask(context.Background(), Task{
			ID: "t-fg-to", WorkspaceID: "ws-1", RuntimeID: "rt-on", IssueID: "i-1",
			AgentID: "ag-1", AuthToken: "mat_1",
			Agent: &AgentData{ID: "ag-1", Name: "a", CustomEnv: map[string]string{"TREE_MARK": mark}},
		}, "claude", 0, quietLog())
		if err == nil && res.Status != "blocked" && res.FailureReason != "timeout" {
			t.Fatalf("expected foreground timeout outcome, got res=%+v err=%v", res, err)
		}
		if !pollUntil(10*time.Second, func() bool { return len(marked(mark)) == 0 }) {
			t.Fatalf("foreground child processes left after timeout: %v", marked(mark))
		}
	})

	t.Run("background real bwrap execution, cancel, and custom-profile refusal", func(t *testing.T) {
		d := New(Config{
			DaemonID: "daemon-bg", WorkspacesRoot: t.TempDir(),
			AgentTimeout: 15 * time.Second, ServerBaseURL: srv.URL,
			HealthPort: unusedLocalPort(t), SandboxMode: sandbox.ModeOn,
			Agents:                     map[string]AgentEntry{"claude": {Path: fakeClaude}},
			RuntimeProfileSandboxModes: map[string]string{"prof-on": "on"},
		}, quietLog())
		d.launcher = l
		d.executionEnvironmentCommand = nil
		d.workspaces["ws-1"] = &workspaceState{workspaceID: "ws-1", runtimeIDs: []string{"rt-builtin", "rt-prof"}, scopedSandboxAck: true}
		d.runtimeIndex["rt-builtin"] = Runtime{ID: "rt-builtin", WorkspaceID: "ws-1", Provider: "claude", Status: "online", Metadata: metaOn}
		d.runtimeIndex["rt-prof"] = Runtime{ID: "rt-prof", WorkspaceID: "ws-1", Provider: "claude", Status: "online", ProfileID: "prof-on", Metadata: metaOn}
		d.recordProfileLaunch("prof-on", fakeClaude, "2.1.200", nil)

		// Built-in runtime runs background output_only inside real bwrap without MULTICA_TOKEN.
		res, err := d.runTask(context.Background(), Task{
			ID: "t-bg-ok", WorkspaceID: "ws-1", RuntimeID: "rt-builtin", AgentID: "ag-1",
			BackgroundJob: "dm_title", BackgroundInput: "hello",
			Agent: &AgentData{ID: "ag-1", Name: "a"},
		}, "claude", 0, quietLog())
		if err != nil || res.Status != "completed" || !strings.Contains(res.Comment, "pid1=bwrap") || !strings.Contains(res.Comment, "tok=unset") {
			t.Fatalf("background ModeOn real bwrap = res=%+v err=%v", res, err)
		}

		// Background cancellation kills detached child tree cleanly.
		mark := fmt.Sprintf("42337.%06d", time.Now().UnixNano()%1000000)
		t.Cleanup(func() {
			for _, pid := range marked(mark) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
		bgLog, bgBuf := egressTestLog()
		ctx, cancel := context.WithCancel(context.Background())
		type bgOutcome struct {
			res TaskResult
			err error
		}
		done := make(chan bgOutcome, 1)
		go func() {
			r, runErr := d.runTask(ctx, Task{
				ID: "t-bg-cancel", WorkspaceID: "ws-1", RuntimeID: "rt-builtin", AgentID: "ag-1",
				BackgroundJob: "dm_title", BackgroundInput: "hang",
				Agent: &AgentData{ID: "ag-1", Name: "a", CustomEnv: map[string]string{"TREE_MARK": mark}},
			}, "claude", 0, bgLog)
			done <- bgOutcome{r, runErr}
		}()
		waitStart := time.Now().Add(20 * time.Second)
		for len(marked(mark)) == 0 {
			select {
			case out := <-done:
				cancel()
				t.Fatalf("background runTask exited before child started: res=%+v err=%v\nlog:\n%s", out.res, out.err, bgBuf.String())
			default:
			}
			if time.Now().After(waitStart) {
				cancel()
				t.Fatalf("background child never started in bwrap\nlog:\n%s", bgBuf.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("background runTask did not return after cancel")
		}
		if !pollUntil(10*time.Second, func() bool { return len(marked(mark)) == 0 }) {
			t.Fatalf("background processes left after cancel: %v", marked(mark))
		}

		// Custom profile refuses background jobs safely.
		if _, err := d.runTask(context.Background(), Task{
			ID: "t-bg-refuse", WorkspaceID: "ws-1", RuntimeID: "rt-prof", AgentID: "ag-1", AuthToken: "mat_1",
			BackgroundJob: "dm_title", Agent: &AgentData{ID: "ag-1", Name: "a"},
		}, "claude", 0, quietLog()); err == nil {
			t.Fatal("expected custom profile background job to be refused")
		}
	})

	t.Run("script real bwrap execution, timeout, cancel, and cleanup", func(t *testing.T) {
		d := New(Config{
			DaemonID: "daemon-script", WorkspacesRoot: t.TempDir(),
			ScriptTimeout: 10 * time.Second, ServerBaseURL: srv.URL,
			HealthPort: unusedLocalPort(t), SandboxMode: sandbox.ModeOff,
			RuntimeProfileSandboxModes: map[string]string{"prof-on": "on"},
		}, quietLog())
		d.launcher = l
		d.executionEnvironmentCommand = nil
		d.workspaces["ws-1"] = &workspaceState{workspaceID: "ws-1", runtimeIDs: []string{"rt-on"}, scopedSandboxAck: true}
		d.runtimeIndex["rt-on"] = Runtime{ID: "rt-on", WorkspaceID: "ws-1", Provider: "claude", Status: "online", ProfileID: "prof-on", Metadata: metaOn}
		d.recordProfileLaunch("prof-on", fakeClaude, "2.1.200", nil)

		res, err := d.runTask(context.Background(), Task{
			ID: "t-script-ok", WorkspaceID: "ws-1", RuntimeID: "rt-on", AgentID: "ag-1", AuthToken: "mat_1",
			Script: &TaskScript{Name: "ok"}, Agent: &AgentData{ID: "ag-1", Name: "a"},
		}, "claude", 0, quietLog())
		if err != nil || res.Status != "completed" || !strings.Contains(res.Comment, "pid1=bwrap") || !strings.Contains(res.Comment, "script-ok") {
			t.Fatalf("script real bwrap = res=%+v err=%v", res, err)
		}

		// Script timeout
		timeoutMark := fmt.Sprintf("43336.%06d", time.Now().UnixNano()%1000000)
		t.Cleanup(func() {
			for _, pid := range marked(timeoutMark) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
		d.cfg.ScriptTimeout = 300 * time.Millisecond
		toRes, toErr := d.runTask(context.Background(), Task{
			ID: "t-script-to", WorkspaceID: "ws-1", RuntimeID: "rt-on", AgentID: "ag-1", AuthToken: "mat_1",
			Script: &TaskScript{Name: "hang", Args: []string{timeoutMark}}, Agent: &AgentData{ID: "ag-1", Name: "a"},
		}, "claude", 0, quietLog())
		if toErr != nil || toRes.Status != "blocked" || toRes.FailureReason != "timeout" {
			t.Fatalf("script timeout = res=%+v err=%v, want blocked/timeout", toRes, toErr)
		}
		if !pollUntil(10*time.Second, func() bool { return len(marked(timeoutMark)) == 0 }) {
			t.Fatalf("script processes left after timeout: %v", marked(timeoutMark))
		}

		// Script cancellation cleans up child tree
		d.cfg.ScriptTimeout = 30 * time.Second
		mark := fmt.Sprintf("43337.%06d", time.Now().UnixNano()%1000000)
		t.Cleanup(func() {
			for _, pid := range marked(mark) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan TaskResult, 1)
		go func() {
			r, _ := d.runTask(ctx, Task{
				ID: "t-script-cancel", WorkspaceID: "ws-1", RuntimeID: "rt-on", AgentID: "ag-1", AuthToken: "mat_1",
				Script: &TaskScript{Name: "hang", Args: []string{mark}}, Agent: &AgentData{ID: "ag-1", Name: "a"},
			}, "claude", 0, quietLog())
			done <- r
		}()
		if !pollUntil(15*time.Second, func() bool { return len(marked(mark)) > 0 }) {
			cancel()
			t.Fatal("script hang child never started in bwrap")
		}
		cancel()
		select {
		case cRes := <-done:
			if cRes.Status != "cancelled" && cRes.Status != "blocked" {
				t.Fatalf("script cancel status = %+v", cRes)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("script runTask did not return after cancel")
		}
		if !pollUntil(10*time.Second, func() bool { return len(marked(mark)) == 0 }) {
			t.Fatalf("script processes left after cancel: %v", marked(mark))
		}
	})
}
