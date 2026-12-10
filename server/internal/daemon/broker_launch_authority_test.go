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
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/readproxy"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTaskRepoLaunchPathRejectsRootTraversalAndSymlinkEscape(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workDir, "escaped")); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		root string
		url  string
	}{
		"empty":          {"", "https://github.com/o/r.git"},
		"relative":       {"rel/dir", "https://github.com/o/r.git"},
		"dot":            {".", "https://github.com/o/r.git"},
		"root":           {"/", "https://github.com/o/r.git"},
		"symlink escape": {workDir, "https://github.com/o/escaped.git"},
		"bad url":        {workDir, "https://github.com/o/.."},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := taskRepoLaunchPath(tc.root, tc.url); err == nil {
				t.Fatalf("taskRepoLaunchPath(%q, %q) = %q, want error", tc.root, tc.url, got)
			}
		})
	}
	got, err := taskRepoLaunchPath(workDir, "https://github.com/o/r.git")
	if err != nil {
		t.Fatalf("valid taskRepoLaunchPath failed: %v", err)
	}
	want := filepath.Join(filepath.Clean(workDir), "r")
	if resolved, rerr := filepath.EvalSymlinks(workDir); rerr == nil {
		want = filepath.Join(resolved, "r")
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRunTaskLaunchAuthorityShimCLISocketServerMatrix(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("POSIX shim integration")
	}
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}

	mc := guardMulticaBin(t)
	origResolve, origExe := resolveSelfExecutable, multicaExe
	resolveSelfExecutable = func() (string, error) { return mc, nil }
	multicaExe = func() (string, error) { return mc, nil }
	t.Cleanup(func() { resolveSelfExecutable, multicaExe = origResolve, origExe })

	toolsDir := t.TempDir()
	if err := os.Symlink(realGit, filepath.Join(toolsDir, "git")); err != nil {
		t.Fatal(err)
	}
	fakeGH := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "gh version 2.99.0"; exit 0; fi
if [ -z "$GH_TOKEN" ]; then echo "NO_TOKEN"; exit 1; fi
printf '%s\n' "$GH_TOKEN"
`
	writeTestExecutable(t, filepath.Join(toolsDir, "gh"), []byte(fakeGH))
	t.Setenv("PATH", toolsDir+":/usr/bin:/bin")

	repoA := "https://github.com/o/a.git"
	repoB := "https://github.com/o/b.git"
	bareA, _ := initLocalBareRepo(t, realGit)
	bareB, _ := initLocalBareRepo(t, realGit)
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+bareA+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", repoA)
	t.Setenv("GIT_CONFIG_KEY_1", "url."+bareB+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_1", repoB)
	t.Setenv("GH_TOKEN", "ambient-must-not-leak")

	type mintRecord struct {
		RepoID     int64
		LaunchPath string
	}

	newEnv := func(t *testing.T, script string) (*Daemon, *gatesuite.GitHub, *[]mintRecord, *sync.Mutex) {
		t.Helper()
		gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/a": 42, "o/b": 43}})
		var mu sync.Mutex
		var mints []mintRecord
		sandboxState := protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/repos"):
				_ = json.NewEncoder(w).Encode(WorkspaceReposResponse{
					WorkspaceID:  "ws-auth",
					Repos:        []RepoData{{URL: repoA}, {URL: repoB}},
					ReposVersion: "v1",
				})
			case strings.Contains(r.URL.Path, "/protected-path-policies/"):
				_, _ = w.Write([]byte(`{"paths":[]}`))
			case strings.HasSuffix(r.URL.Path, "/github/token"):
				var req struct {
					LaunchPath  string            `json:"launch_path"`
					RepoID      int64             `json:"repo_id"`
					Permissions map[string]string `json:"permissions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				mints = append(mints, mintRecord{RepoID: req.RepoID, LaunchPath: req.LaunchPath})
				mu.Unlock()
				tok, exp, err := mintGatesuiteToken(gh, req.RepoID, req.Permissions)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      tok,
					"expires_at": exp,
					"bot_login":  "multica-test-app[bot]",
				})
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		t.Cleanup(srv.Close)

		fakeClaude := filepath.Join(t.TempDir(), "claude")
		writeTestExecutable(t, fakeClaude, []byte(script))
		d := &Daemon{
			client:         NewClient(srv.URL),
			logger:         quietLog(),
			localPathLocks: NewLocalPathLocker(),
			workspaces: map[string]*workspaceState{
				"ws-auth": newWorkspaceState("ws-auth", nil, "v1", []RepoData{{URL: repoA}, {URL: repoB}}, nil),
			},
			activeEnvRoots: make(map[string]int),
			runtimeIndex:   map[string]Runtime{"rt": {ID: "rt", Provider: "claude"}},
			launcher:       &recordingLauncher{},
			repoCache:      repocache.New(t.TempDir(), quietLog()),
			sandboxState:   sandboxState,
			cfg: Config{
				DaemonID:       "daemon-auth",
				WorkspacesRoot: t.TempDir(),
				AgentTimeout:   60 * time.Second,
				ServerBaseURL:  srv.URL,
				HealthPort:     unusedLocalPort(t),
				SandboxMode:    sandbox.ModeOn,
				Broker: &BrokerConfig{
					TokenSource:   "server",
					APIBase:       gh.URL,
					ReadMarginSec: 120,
					RepoIDs:       map[string]int64{"o/a": 42, "o/b": 43},
				},
				Agents: map[string]AgentEntry{"claude": {Path: fakeClaude}},
			},
		}
		d.activeStores, d.deletingStores = make(map[string]int), make(map[string]bool)
		d.activeStoresCond = sync.NewCond(&d.activeStoresMu)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		d.cfg.HealthPort = ln.Addr().(*net.TCPAddr).Port
		healthCtx, healthCancel := context.WithCancel(context.Background())
		t.Cleanup(func() {
			healthCancel()
			_ = ln.Close()
		})
		go d.serveHealth(healthCtx, ln, time.Now())
		t.Cleanup(d.waitBackgroundSyncs)
		return d, gh, &mints, &mu
	}

	t.Run("elevated task denies raw gh routes before and after synthetic checkout while keeping read proxy", func(t *testing.T) {
		script := `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
IFS= read -r _
# Raw broker routes, sent straight to the socket this run was given. Each
# names repo A explicitly, so a missing elevation gate would mint and return
# 200. An elevated run must get 403 from every route, before and after checkout.
# Each probe reports "<status>/<reason>". reason=elev means the body is the
# launch-derived elevation denial; reason=other means a different denial (for
# example the repo allowlist), which must not satisfy this test on its own.
raw() {
  b=$(mktemp)
  c=$(curl -sS --max-time 10 --unix-socket "$MULTICA_BROKER_SOCKET" -o "$b" \
    -w '%{http_code}' -X POST -H 'Content-Type: application/json' \
    -H 'X-Multica-Stale-Token: stale' -d '{"repo":"o/a"}' "http://broker$1" 2>/dev/null || echo 000)
  if grep -q 'an elevated run reads through the read proxy' "$b"; then m=elev; else m=other; fi
  rm -f "$b"
  printf '%s/%s' "$c" "$m"
}
pre_read=$(raw /readtoken)
pre_cur=$(raw /readtoken/current)
pre_refresh=$(raw /readtoken/refresh)
checkout_dir=$("$MULTICA_CLI_PATH" repo checkout "$REPO_A" 2>/dev/null)
checkout_rc=$?
post_read=$(raw /readtoken)
post_cur=$(raw /readtoken/current)
post_refresh=$(raw /readtoken/refresh)
r_sock=absent
if [ -n "$` + readproxy.SocketEnv + `" ] && [ -S "$` + readproxy.SocketEnv + `" ]; then r_sock=present; fi
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"pre_read=%s pre_cur=%s pre_refresh=%s checkout_rc=%d post_read=%s post_cur=%s post_refresh=%s r_sock=%s"}\n' \
  "$pre_read" "$pre_cur" "$pre_refresh" "$checkout_rc" "$post_read" "$post_cur" "$post_refresh" "$r_sock"
`
		d, gh, mints, mu := newEnv(t, script)
		if err := d.repoCache.Sync("ws-auth", []repocache.RepoInfo{{URL: repoA}}); err != nil {
			t.Fatalf("seed cache: %v", err)
		}
		_, headSHA := initLocalBareRepo(t, realGit)
		_ = headSHA
		bareCache := d.repoCache.BarePath("ws-auth", repoA)
		cmdHead := exec.Command(realGit, "-C", bareCache, "rev-parse", "refs/remotes/origin/main")
		outHead, err := cmdHead.Output()
		if err != nil {
			t.Fatalf("resolve bare head: %v", err)
		}
		pinnedHead := strings.TrimSpace(string(outHead))
		task := Task{
			ID: "task-elev", WorkspaceID: "ws-auth", RuntimeID: "rt", IssueID: "issue-elev",
			AgentID: "agent-1", AuthToken: "mat_elev", RemoteMCPDaemonToken: "mdt_elev",
			Profile: "elevated", PinnedRepo: "github.com/o/a",
			PinnedBaseSHA: pinnedHead, PinnedHeadSHA: pinnedHead,
			Agent: &AgentData{ID: "agent-1", Name: "elev", CustomEnv: map[string]string{"REPO_A": repoA}},
		}
		res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
		if err != nil || res.Status != "completed" {
			t.Fatalf("runTask = %+v, %v", res, err)
		}
		t.Logf("elevated probes: %s", res.Comment)
		for _, want := range []string{"pre_read=403/elev", "pre_cur=403/elev", "pre_refresh=403/elev", "checkout_rc=0", "post_read=403/elev", "post_cur=403/elev", "post_refresh=403/elev", "r_sock=present"} {
			if !strings.Contains(res.Comment, want) {
				t.Fatalf("elevated output %q missing %q", res.Comment, want)
			}
		}
		mu.Lock()
		gotMints := len(*mints)
		mu.Unlock()
		if gotMints != 0 || len(gh.Mints()) != 0 {
			t.Fatalf("elevated task minted %d/%d raw tokens", gotMints, len(gh.Mints()))
		}
	})

	t.Run("intake task pinned to A allows only A and rejects B pre and post checkout", func(t *testing.T) {
		script := `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
IFS= read -r _
mkdir -p repo-b && (cd repo-b && git init -q && git remote add origin https://github.com/o/b.git)
deny_r=ok
gh pr view 1 -R o/b >/dev/null 2>&1 && deny_r=allowed || deny_r=denied
deny_url=ok
gh pr view https://github.com/o/b/pull/1 >/dev/null 2>&1 && deny_url=allowed || deny_url=denied
deny_api=ok
gh api /repos/o/b/pulls/1 >/dev/null 2>&1 && deny_api=allowed || deny_api=denied
deny_cwd=ok
(cd repo-b && gh pr view 1 >/dev/null 2>&1) && deny_cwd=allowed || deny_cwd=denied
allow_a=failed
tok_a=$(gh pr view 1 2>/dev/null) && [ -n "$tok_a" ] && allow_a=ok
raw_code() {
  curl -sS --max-time 5 --unix-socket "$MULTICA_BROKER_SOCKET" -o /dev/null -w '%{http_code}' \
    -X POST -H 'Content-Type: application/json' -H "X-Multica-Stale-Token: $tok_a" \
    -d "$2" "http://broker$1" 2>/dev/null || echo 000
}
pre_raw="$(raw_code /readtoken '{"repo":"o/b"}')/$(raw_code /readtoken '{"repo_id":43}')/$(raw_code /readtoken/refresh '{"repo_id":43}')"
checkout_dir=$("$MULTICA_CLI_PATH" repo checkout "$REPO_A" 2>/dev/null)
checkout_rc=$?
post_deny_r=ok
gh pr view 1 -R o/b >/dev/null 2>&1 && post_deny_r=allowed || post_deny_r=denied
post_raw="$(raw_code /readtoken '{"repo":"o/b"}')/$(raw_code /readtoken '{"repo_id":43}')/$(raw_code /readtoken/refresh '{"repo_id":43}')"
post_allow_a=failed
tok_a2=$(cd "$checkout_dir" && gh pr view 1 2>/dev/null) && [ "$tok_a2" = "$tok_a" ] && post_allow_a=ok
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"r=%s url=%s api=%s cwd=%s a=%s pre_raw=%s checkout_rc=%d post_r=%s post_raw=%s post_a=%s"}\n' \
  "$deny_r" "$deny_url" "$deny_api" "$deny_cwd" "$allow_a" "$pre_raw" "$checkout_rc" "$post_deny_r" "$post_raw" "$post_allow_a"
`
		d, gh, mints, mu := newEnv(t, script)
		task := Task{
			ID: "task-intake", WorkspaceID: "ws-auth", RuntimeID: "rt", IssueID: "issue-intake",
			AgentID: "agent-1", AuthToken: "mat_intake", RemoteMCPDaemonToken: "mdt_intake",
			Profile: "restricted", IntakeRun: true, PinnedRepo: "github.com/o/a", PinnedBranch: "main",
			Agent: &AgentData{ID: "agent-1", Name: "intake", CustomEnv: map[string]string{"REPO_A": repoA}},
		}
		res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
		if err != nil || res.Status != "completed" {
			t.Fatalf("runTask = %+v, %v", res, err)
		}
		for _, want := range []string{"r=denied", "url=denied", "api=denied", "cwd=denied", "a=ok", "pre_raw=403/403/403", "checkout_rc=0", "post_r=denied", "post_raw=403/403/403", "post_a=ok"} {
			if !strings.Contains(res.Comment, want) {
				t.Fatalf("intake output %q missing %q", res.Comment, want)
			}
		}
		mu.Lock()
		gotMints := slices.Clone(*mints)
		mu.Unlock()
		if len(gotMints) == 0 {
			t.Fatal("expected at least one mint for repo 42")
		}
		for _, m := range gotMints {
			if m.RepoID != 42 || !strings.HasSuffix(m.LaunchPath, string(filepath.Separator)+"a") {
				t.Fatalf("unexpected intake mint %+v: want repo 42 with canonical descendant /a", m)
			}
		}
		gh.AssertClean(t, 42, gatesuite.ReadPerms, gatesuite.Perms{"contents": "read", "metadata": "read"})
	})

	t.Run("ordinary restricted task rejects ambiguous zero-arg and reads A or B with separate grants", func(t *testing.T) {
		script := `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
IFS= read -r _
ambig=ok
gh pr view 1 >/dev/null 2>&1 && ambig=allowed || ambig=denied
tok_a=$(gh pr view 1 -R o/a 2>/dev/null)
tok_b=$(gh pr view 1 --repo https://github.com/o/b.git 2>/dev/null)
mkdir -p repo-b && (cd repo-b && git init -q && git remote add origin https://github.com/o/b.git)
tok_b_cwd=$(cd repo-b && gh pr view 1 2>/dev/null)
same_ab=diff
if [ "$tok_a" = "$tok_b" ]; then same_ab=same; fi
reuse_b=diff
if [ "$tok_b" = "$tok_b_cwd" ]; then reuse_b=same; fi
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"ambig=%s same_ab=%s reuse_b=%s"}\n' \
  "$ambig" "$same_ab" "$reuse_b"
`
		d, gh, mints, mu := newEnv(t, script)
		task := Task{
			ID: "task-ord", WorkspaceID: "ws-auth", RuntimeID: "rt", IssueID: "issue-ord",
			AgentID: "agent-1", AuthToken: "mat_ord", RemoteMCPDaemonToken: "mdt_ord",
			Profile: "restricted",
			Agent:   &AgentData{ID: "agent-1", Name: "ord"},
		}
		res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
		if err != nil || res.Status != "completed" {
			t.Fatalf("runTask = %+v, %v", res, err)
		}
		for _, want := range []string{"ambig=denied", "same_ab=diff", "reuse_b=same"} {
			if !strings.Contains(res.Comment, want) {
				t.Fatalf("ordinary output %q missing %q", res.Comment, want)
			}
		}
		mu.Lock()
		gotMints := slices.Clone(*mints)
		mu.Unlock()
		wantIDs := []int64{42, 43}
		var gotIDs []int64
		for _, m := range gotMints {
			gotIDs = append(gotIDs, m.RepoID)
			if !filepath.IsAbs(m.LaunchPath) {
				t.Fatalf("non-absolute launch path: %+v", m)
			}
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("ordinary task minted repo IDs %v, want %v (mints=%+v)", gotIDs, wantIDs, gotMints)
		}
		if u := gh.Unrevoked(); len(u) != 0 {
			t.Fatalf("tokens left unrevoked after runTask exit: %v", u)
		}
		if len(gh.Mints()) != 2 {
			t.Fatalf("expected 2 mints (42 and 43), got %d", len(gh.Mints()))
		}
	})

	t.Run("intake task with missing or malformed pin refuses all raw read routes before mint", func(t *testing.T) {
		for _, tc := range []struct {
			name, repo, branch string
		}{
			{name: "missing branch", repo: "github.com/o/a", branch: ""},
			{name: "malformed repo", repo: "not-a-github-repo", branch: "main"},
			{name: "empty repo", repo: "", branch: "main"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				script := `#!/bin/sh
case "$*" in *--version*) echo 9.9.9; exit 0;; esac
IFS= read -r _
raw() {
  curl -sS --max-time 5 --unix-socket "$MULTICA_BROKER_SOCKET" -o /dev/null -w '%{http_code}' \
    -X POST -H 'Content-Type: application/json' -d '{"repo":"o/a"}' "http://broker$1" 2>/dev/null || echo 000
}
r1=$(raw /readtoken)
r2=$(raw /readtoken/current)
r3=$(raw /readtoken/refresh)
printf '%s\n' '{"type":"system","session_id":"s1"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","result":"probes=%s/%s/%s"}\n' "$r1" "$r2" "$r3"
`
				d, gh, mints, mu := newEnv(t, script)
				task := Task{
					ID: "task-intake-bad", WorkspaceID: "ws-auth", RuntimeID: "rt", IssueID: "issue-bad",
					AgentID: "agent-1", AuthToken: "mat_bad", RemoteMCPDaemonToken: "mdt_bad",
					Profile: "restricted", IntakeRun: true, PinnedRepo: tc.repo, PinnedBranch: tc.branch,
					Agent: &AgentData{ID: "agent-1", Name: "intake-bad"},
				}
				res, err := d.runTask(context.Background(), task, "claude", 0, quietLog())
				if err != nil || res.Status != "completed" {
					t.Fatalf("runTask = %+v, %v", res, err)
				}
				if !strings.Contains(res.Comment, "probes=403/403/403") {
					t.Fatalf("unexpected probe output %q, want probes=403/403/403", res.Comment)
				}
				mu.Lock()
				gotMints := len(*mints)
				mu.Unlock()
				if gotMints != 0 || len(gh.Mints()) != 0 {
					t.Fatalf("invalid intake pin minted %d/%d tokens", gotMints, len(gh.Mints()))
				}
			})
		}
	})
}

var _ = io.Discard
