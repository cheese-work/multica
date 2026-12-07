//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/pelletier/go-toml/v2"
)

// CHE-11402 (replaces CHE-6506, A4d-7b): real runTask + bwrap evidence that a
// fake claude runs `multica repo checkout` through the S5 daemon path (creating
// a shared-objects checkout and starting the run's broker), calls `gh api`
// through the shim and broker, triggers one read-token refresh (revoking the
// first token), and has every remaining token revoked when the run ends.

// brokerFlowClaude runs inside bwrap via runTask. It never prints a token
// value: only status words and HTTP codes.
const brokerFlowClaude = `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
IFS= read -r _
read -r p1 < /proc/1/comm
before_sock=absent
if [ -n "$MULTICA_BROKER_SOCKET" ] && [ -e "$MULTICA_BROKER_SOCKET" ]; then before_sock=present; fi
checkout_dir=$("$MULTICA_CLI_PATH" repo checkout "$REPO_URL" 2>/dev/null)
checkout_rc=$?
layout=missing
if [ "$checkout_rc" -eq 0 ] && [ -d "$checkout_dir/.git" ] && [ -f "$checkout_dir/.git/objects/info/alternates" ]; then
  layout=shared
fi
head_sha=$(git -C "$checkout_dir" rev-parse HEAD 2>/dev/null || echo failed)
after_sock=absent
if [ -n "$MULTICA_BROKER_SOCKET" ] && [ -S "$MULTICA_BROKER_SOCKET" ]; then after_sock=present; fi
gh1=$(gh api /repos/o/r/pulls/1 2>/dev/null | tr -d '\r\n')
[ -n "$gh1" ] || gh1=failed
gh2=$(gh api /repos/o/r/pulls/2 2>/dev/null | tr -d '\r\n')
[ -n "$gh2" ] || gh2=failed
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pid1=%s before_sock=%s checkout_rc=%d layout=%s head=%s after_sock=%s gh1=%s gh2=%s"}\n' \
  "$p1" "$before_sock" "$checkout_rc" "$layout" "$head_sha" "$after_sock" "$gh1" "$gh2"
`

// fakeGHAPI is a test-created gh executable that forwards `gh api <path>` to
// the fake GitHub API through the sandbox egress proxy and prints only the
// HTTP status code (never the token).
const fakeGHAPI = `#!/bin/sh
if [ "$1" != "api" ] || [ -z "$2" ]; then
  echo "unexpected-args"
  exit 1
fi
if [ -z "$GH_TOKEN" ]; then
  echo "no-token"
  exit 1
fi
code=$(curl -sS --max-time 15 --proxytunnel -o /dev/null -w '%{http_code}' \
  -H "Authorization: Bearer $GH_TOKEN" "${FAKE_GH_API}${2}" 2>/dev/null || echo 000)
echo "$code"
[ "$code" = "200" ]
`

// initLocalBareRepo creates a local bare git repository with one commit on
// main and returns its path and HEAD commit SHA.
func initLocalBareRepo(t *testing.T, realGit string) (bareDir, baseCommit string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "origin.git")
	work := filepath.Join(root, "seed")
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + filepath.Dir(realGit) + ":/usr/bin:/bin",
			"HOME=" + root,
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.test",
			"GIT_TERMINAL_PROMPT=0",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(root, "init", "--bare", "-b", "main", bareDir)
	run(root, "init", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "README.md")
	run(work, "commit", "-m", "initial")
	baseCommit = run(work, "rev-parse", "HEAD")
	run(work, "push", bareDir, "main")
	return bareDir, baseCommit
}

// unusedLocalPort returns a free ephemeral loopback port so an unsandboxed run
// can never accidentally talk to a live host daemon on 19514.
func unusedLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// TestRunTaskOnCheckoutGHShimRefreshAndRevoke proves CHE-11402 AC 1 to 4
// through real runTask + bwrap + S5 daemon API + broker shims + gatesuite.
func TestRunTaskOnCheckoutGHShimRefreshAndRevoke(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}

	// Build the real multica CLI binary before narrowing PATH.
	mc := guardMulticaBin(t)
	origResolve, origExe := resolveSelfExecutable, multicaExe
	resolveSelfExecutable = func() (string, error) { return mc, nil }
	multicaExe = func() (string, error) { return mc, nil }
	t.Cleanup(func() { resolveSelfExecutable, multicaExe = origResolve, origExe })

	const repoURL = "https://github.com/o/r.git"
	localBare, baseCommit := initLocalBareRepo(t, realGit)

	// Rewrite repoURL to the local bare repository for host-side repocache git
	// calls so checkout never touches external networks while keeping the
	// github.com/o/r identity required by the broker pin.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+localBare+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoURL)

	// Not a real credential: verifies ambient GH_TOKEN never reaches fake gh.
	t.Setenv("GH_TOKEN", "broker-flow-test-placeholder")

	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})

	// Allow the sandbox egress proxy to dial the local gatesuite server.
	runEgressAllowLoopback = true
	t.Cleanup(func() { runEgressAllowLoopback = false })

	d, task, _ := launchDaemon(t, sandbox.ModeOn, hostSandbox(t))
	agent.SetRestrictedEnv(true)
	t.Cleanup(func() { agent.SetRestrictedEnv(false) })

	// Replace launchDaemon's fake tools on PATH with real git + our test-created
	// fake gh, keeping outer host wrappers off PATH.
	toolsDir := t.TempDir()
	if err := os.Symlink(realGit, filepath.Join(toolsDir, "git")); err != nil {
		t.Fatal(err)
	}
	writeTestExecutable(t, filepath.Join(toolsDir, "gh"), []byte(fakeGHAPI))
	t.Setenv("PATH", toolsDir+":/usr/bin:/bin")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/workspaces/" + task.WorkspaceID + "/repos":
			_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
				WorkspaceID:  task.WorkspaceID,
				Repos:        []RepoData{{URL: repoURL}},
				ReposVersion: "v1",
			})
		case "/api/daemon/workspaces/" + task.WorkspaceID + "/protected-path-policies/" + BrokerPolicyName:
			_, _ = w.Write([]byte(`{"paths":[]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)

	d.client = NewClient(srv.URL)
	d.cfg.ServerBaseURL = srv.URL
	d.cfg.HealthPort = unusedLocalPort(t)
	d.cfg.Broker = brokerTestConfig(t, gh)
	d.repoCache = repocache.New(t.TempDir(), quietLog())
	t.Cleanup(d.waitBackgroundSyncs)
	if err := d.repoCache.Sync(task.WorkspaceID, []repocache.RepoInfo{{URL: repoURL}}); err != nil {
		t.Fatalf("seed repo cache: %v", err)
	}
	d.workspaces[task.WorkspaceID] = newWorkspaceState(task.WorkspaceID, nil, "v1", []RepoData{{URL: repoURL}}, nil)

	fake := filepath.Join(t.TempDir(), "claude")
	writeTestExecutable(t, fake, []byte(brokerFlowClaude))
	d.cfg.Agents = map[string]AgentEntry{"claude": {Path: fake}}
	task.Repos = []RepoData{{URL: repoURL}}
	task.Agent.CustomEnv = map[string]string{
		"REPO_URL":    repoURL,
		"FAKE_GH_API": gh.URL,
	}

	logger, buf := egressTestLog()
	res, err := d.runTask(context.Background(), task, "claude", 0, logger)
	if err != nil || res.Status != "completed" {
		t.Fatalf("runTask = %+v, %v\nlog:\n%s", res, err, buf.String())
	}
	t.Logf("fake claude saw: %s", res.Comment)
	t.Logf("fake GitHub calls: %v", gh.Calls())

	// AC 1: multica repo checkout inside bwrap creates a shared-objects checkout and starts the broker.
	if !strings.Contains(res.Comment, "pid1=bwrap") {
		t.Errorf("AC1: fake claude did not run inside bwrap: %q", res.Comment)
	}
	if !strings.Contains(res.Comment, "before_sock=absent") {
		t.Errorf("AC1: broker socket already existed before checkout: %q", res.Comment)
	}
	if !strings.Contains(res.Comment, "checkout_rc=0") || !strings.Contains(res.Comment, "layout=shared") {
		t.Errorf("AC1: multica repo checkout did not create a shared-objects checkout: %q", res.Comment)
	}
	if !strings.Contains(res.Comment, "head="+baseCommit) {
		t.Errorf("AC1: shared-objects checkout could not resolve HEAD %s inside sandbox: %q", baseCommit, res.Comment)
	}
	if !strings.Contains(res.Comment, "after_sock=present") {
		t.Errorf("AC1: checkout did not start the run broker socket: %q", res.Comment)
	}

	// AC 2: gh api reaches the fake GitHub API with a broker-minted read token.
	if !strings.Contains(res.Comment, "gh1=200") || !strings.Contains(res.Comment, "gh2=200") {
		t.Errorf("AC2: gh api did not reach fake GitHub API with broker tokens: %q (calls=%v)", res.Comment, gh.Calls())
	}

	// AC 3: one refresh happened (2 mints) and the fake API recorded DELETE of
	// the first token before the second gh api call succeeded with the refreshed token.
	if mints := gh.Mints(); len(mints) != 2 {
		t.Errorf("AC3: got %d token mints, want 2 (initial + 1 refresh): %+v", len(mints), mints)
	}
	wantCalls := []string{
		"GET /repos/o/r/pulls/1 200",
		"DELETE /installation/token 204",
		"GET /repos/o/r/pulls/2 200",
		"DELETE /installation/token 204",
	}
	if got := gh.Calls(); !slices.Equal(got, wantCalls) {
		t.Errorf("AC3/AC4: fake GitHub calls = %v, want %v", got, wantCalls)
	}

	// AC 4: run end revoked every remaining token and every mint stayed within read scope.
	gh.AssertClean(t, 42, gatesuite.ReadPerms)
}

// TestRunTaskOnCodexShellEnvAndMulticaCLIServerHostnameThroughBwrap verifies
// that when sandbox=on launches with a hostname-based MULTICA_SERVER_URL (such
// as a Tailscale MagicDNS host) and a Codex-style shell_environment_policy
// allowlist, `multica` CLI subprocesses retain HTTP_PROXY/HTTPS_PROXY/NO_PROXY
// and reach the server through the egress proxy without in-sandbox DNS.
func TestRunTaskOnCodexShellEnvAndMulticaCLIServerHostnameThroughBwrap(t *testing.T) {
	mc := guardMulticaBin(t)
	origResolve, origExe := resolveSelfExecutable, multicaExe
	resolveSelfExecutable = func() (string, error) { return mc, nil }
	multicaExe = func() (string, error) { return mc, nil }
	t.Cleanup(func() { resolveSelfExecutable, multicaExe = origResolve, origExe })

	const serverHost = "server.tailnet.example"
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/issues/00000000-0000-0000-0000-000000000001" {
			_, _ = w.Write([]byte(`{"id":"00000000-0000-0000-0000-000000000001","identifier":"CHE-1","title":"ok"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer apiSrv.Close()
	apiAddr := strings.TrimPrefix(apiSrv.URL, "http://")
	_, apiPort, _ := net.SplitHostPort(apiAddr)

	// Host-side proxy socket standing in for egress.Proxy resolving serverHost
	// on the host and dialing apiSrv.
	egDir, err := os.MkdirTemp("", "eg-dns-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(egDir) })
	egSock := filepath.Join(egDir, "e.sock")
	egLn, err := net.Listen("unix", egSock)
	if err != nil {
		t.Fatal(err)
	}
	defer egLn.Close()
	proxySeen := make(chan string, 4)
	go func() {
		for {
			c, err := egLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var buf [4096]byte
				n, err := c.Read(buf[:])
				if err != nil || n == 0 {
					return
				}
				line, _, _ := strings.Cut(string(buf[:n]), "\r\n")
				proxySeen <- line
				up, err := net.Dial("tcp", apiAddr)
				if err != nil {
					return
				}
				defer up.Close()
				if strings.HasPrefix(line, "CONNECT ") {
					_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				} else {
					_, _ = up.Write(buf[:n])
				}
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()

	f := newSpecFixture(t)
	codexHome := filepath.Join(f.root, "codex-home")
	mkdirs(t, codexHome)
	agentEnv := map[string]string{
		"PATH":               filepath.Dir(mc) + ":/usr/bin:/bin",
		"CODEX_HOME":         codexHome,
		"MULTICA_TOKEN":      "mat_dns_test",
		"MULTICA_SERVER_URL": "http://" + serverHost + ":" + apiPort,
	}
	codexEnv := codexShellEnvForLaunch("codex", sandbox.ModeOn, agentEnv, false)
	if err := configureCodexTaskShellEnvironment("codex", codexHome, nil, codexEnv, nil, quietLog()); err != nil {
		t.Fatalf("configureCodexTaskShellEnvironment: %v", err)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		ShellEnvironmentPolicy struct {
			IncludeOnly []string `toml:"include_only"`
		} `toml:"shell_environment_policy"`
	}
	if err := toml.Unmarshal(cfgBytes, &parsed); err != nil {
		t.Fatalf("parse config.toml: %v\n%s", err, cfgBytes)
	}
	for _, want := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY"} {
		if !slices.Contains(parsed.ShellEnvironmentPolicy.IncludeOnly, want) {
			t.Fatalf("config.toml missing %s in include_only %v:\n%s", want, parsed.ShellEnvironmentPolicy.IncludeOnly, cfgBytes)
		}
	}

	dDir, err := os.MkdirTemp("", "eg-dapi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dDir) })
	dSock := filepath.Join(dDir, "d.sock")
	dLn, err := net.Listen("unix", dSock)
	if err != nil {
		t.Fatal(err)
	}
	defer dLn.Close()

	in := f.in
	in.Env = agentEnv
	in.Env["NO_PROXY"] = "*.example,*"
	in.Env["no_proxy"] = "*.example"
	in.DaemonExe = mc
	in.EgressSocket = egSock
	in.NoDaemonAPI = true
	spec, _ := buildRunSandboxSpec(in)
	spec.CredentialSocket = dSock
	// Simulate Codex filtering the sandboxed process environment down to
	// shell_environment_policy.include_only keys (removing everything else),
	// then invoke `multica issue get` against the hostname URL.
	spec.Argv = []string{"/bin/sh", "-c", `
set -e
# Confirm Codex allowlist keys survived into the sandboxed process and NO_PROXY was pinned.
[ "$NO_PROXY" = "127.0.0.1,localhost" ]
[ -n "$HTTP_PROXY" ] && [ -n "$HTTPS_PROXY" ]
exec env -i PATH="$PATH" HTTP_PROXY="$HTTP_PROXY" HTTPS_PROXY="$HTTPS_PROXY" NO_PROXY="$NO_PROXY" http_proxy="$http_proxy" https_proxy="$https_proxy" no_proxy="$no_proxy" MULTICA_TOKEN="$MULTICA_TOKEN" MULTICA_SERVER_URL="$MULTICA_SERVER_URL" "` + mc + `" issue get 00000000-0000-0000-0000-000000000001 --output json`}
	l := hostSandbox(t)
	run, err := l.Command(context.Background(), spec)
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	defer run.Close()
	out, err := run.Cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("multica inside bwrap failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `"identifier": "CHE-1"`) && !strings.Contains(string(out), `"identifier":"CHE-1"`) {
		t.Fatalf("unexpected multica output:\n%s", out)
	}
	select {
	case reqLine := <-proxySeen:
		if !strings.Contains(reqLine, serverHost+":"+apiPort) {
			t.Fatalf("proxy saw %q, want %s:%s", reqLine, serverHost, apiPort)
		}
	default:
		t.Fatal("proxy saw no proxied request")
	}
}
