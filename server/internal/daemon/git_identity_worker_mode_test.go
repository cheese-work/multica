package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/daemon/gatesuite"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// CHE-12617: bot-mode git identity must route correctly in both daemon modes.
// Standalone: task routes ride HealthPort. Supervised worker: the supervisor
// owns HealthPort and tasks reach the daemon on the generation-private task
// listener. With a push broker configured, both modes stay broker-confined:
// bot attribution, no credential helper or HTTPS push URL, no raw token.

type daemonMode struct {
	name   string
	worker bool
}

var daemonModes = []daemonMode{{"standalone", false}, {"worker", true}}

// newModeDaemon returns a daemon in the given mode plus the handler its task
// routes are served by (healthMux standalone, taskMux in worker mode) and the
// port tasks are told to use.
func newModeDaemon(t *testing.T, serverURL string, broker bool, m daemonMode) (*Daemon, http.Handler, int) {
	t.Helper()
	d := newBrokerRefusalTestDaemon(t, serverURL, broker)
	if !m.worker {
		h := d.healthMux(time.Now())
		return d, h, d.cfg.HealthPort
	}
	d.cfg.WorkerMode = true
	d.cfg.TaskListenAddr = "127.0.0.1:0"
	addr, err := d.StartTaskListener()
	if err != nil {
		t.Fatalf("StartTaskListener: %v", err)
	}
	t.Cleanup(d.closeTaskListener)
	_, portStr, _ := net.SplitHostPort(addr)
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil || port == d.cfg.HealthPort {
		t.Fatalf("task listener port %q must be set and differ from HealthPort %d", portStr, d.cfg.HealthPort)
	}
	h := d.taskMux(time.Now())
	return d, h, port
}

func checkoutVia(t *testing.T, h http.Handler, workDir string) *httptest.ResponseRecorder {
	t.Helper()
	payload, _ := json.Marshal(repoCheckoutRequest{
		URL: "https://github.com/acme/demo", WorkspaceID: "ws-1", TaskID: "task-1", WorkDir: workDir,
	})
	req := httptest.NewRequest(http.MethodPost, "/repo/checkout", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer mat_bot_mode")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func botTask(workDir string) activeRepoCheckoutTask {
	return activeRepoCheckoutTask{
		WorkspaceID: "ws-1", TaskID: "task-1", AgentName: "Emacs", WorkDir: workDir,
		RuntimeOwnerID: "owner-1", InitiatorID: "owner-1", AgentGitIdentityMode: "bot",
	}
}

// brokerPushRig is a real run broker pinned through the daemon's checkout
// route: a bare cache, a task checkout on its own branch, and a bare "GitHub"
// remote the broker pushes to.
type brokerPushRig struct {
	remote, work, branch string
	rb                   *runBroker
	cache                *brokerPushCache
}

// brokerPushCache hands the checkout route the prepared worktree.
type brokerPushCache struct {
	*recordingRepoCache
	bare, work, branch string
}

func (c *brokerPushCache) BarePath(_, _ string) string { return c.bare }

func (c *brokerPushCache) CreateWorktree(p repocache.WorktreeParams) (*repocache.WorktreeResult, error) {
	if _, err := c.recordingRepoCache.CreateWorktree(p); err != nil {
		return nil, err
	}
	return &repocache.WorktreeResult{Path: c.work, BranchName: c.branch}, nil
}

func pushGit(t *testing.T, realGit, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(realGit, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newBrokerPushRig configures d with a broker against a fake GitHub App and
// registers the bot task holding that broker. git on PATH is a wrapper that
// sends the push of https://github.com/acme/demo to a local bare remote.
func newBrokerPushRig(t *testing.T, d *Daemon) *brokerPushRig {
	t.Helper()
	realGit := "/usr/bin/git" // not PATH's git: a host wrapper may need credentials
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"acme/demo": 42}})
	cfg := brokerTestConfig(t, gh)
	cfg.RepoIDs = map[string]int64{"acme/demo": 42}
	d.cfg.Broker = cfg

	root := t.TempDir()
	r := &brokerPushRig{remote: filepath.Join(root, "remote.git"), work: filepath.Join(root, "work"), branch: "agent/x/task-1"}
	bare := filepath.Join(root, "cache.git")
	pushGit(t, realGit, root, "init", "--bare", "-b", "main", r.remote)
	pushGit(t, realGit, root, "clone", r.remote, filepath.Join(root, "seed"))
	pushGit(t, realGit, filepath.Join(root, "seed"), "commit", "--allow-empty", "-m", "base")
	pushGit(t, realGit, filepath.Join(root, "seed"), "push", "origin", "main")
	pushGit(t, realGit, root, "clone", "--bare", r.remote, bare)
	pushGit(t, realGit, root, "clone", "--shared", "--no-checkout", bare, r.work)
	pushGit(t, realGit, r.work, "checkout", "-b", r.branch, "origin/main")
	pushGit(t, realGit, r.work, "remote", "remove", "origin")

	wrapper := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nfor a; do shift; [ \"$a\" = https://github.com/acme/demo ] && a='%s'; set -- \"$@\" \"$a\"; done\nexec '%s' \"$@\"\n", r.remote, realGit)
	if err := os.WriteFile(filepath.Join(wrapper, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))

	rb, err := applyRunBroker(sandbox.ModeOn, true, cfg, nil, Task{ID: "task-1"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatalf("applyRunBroker: %v", err)
	}
	t.Cleanup(rb.Close)
	r.rb = rb
	r.cache = &brokerPushCache{recordingRepoCache: &recordingRepoCache{lookupPath: bare}, bare: bare, work: r.work, branch: r.branch}
	d.repoCache = r.cache
	task := botTask(r.work)
	task.Broker = rb
	d.registerActiveRepoCheckoutTask("mat_bot_mode", task)
	return r
}

func (r *brokerPushRig) remoteRef(t *testing.T, ref string) string {
	t.Helper()
	out, _ := exec.Command("/usr/bin/git", "-C", r.remote, "rev-parse", "--verify", "--quiet", ref).Output()
	return strings.TrimSpace(string(out))
}

// serveMode serves the mode's task routes on the port a task is told to use
// and returns that route's base URL: the task listener in worker mode, a
// stand-in for HealthPort standalone (the test cannot bind the fixed port).
func serveMode(t *testing.T, d *Daemon, h http.Handler, m daemonMode) string {
	t.Helper()
	if !m.worker {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.serveTaskListener(ctx, d.taskLn, time.Now())
	return "http://" + d.TaskListenAddr()
}

func TestBrokerConfinedPushInStandaloneAndWorkerModes(t *testing.T) {
	for _, m := range daemonModes {
		t.Run(m.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := tokenCountingServer(t, &calls)
			d, h, _ := newModeDaemon(t, srv.URL, true, m)
			r := newBrokerPushRig(t, d)
			base := serveMode(t, d, h, m)
			const realGit = "/usr/bin/git"

			// Check out through the task's route, as the CLI does.
			payload, _ := json.Marshal(repoCheckoutRequest{
				URL: "https://github.com/acme/demo", WorkspaceID: "ws-1", TaskID: "task-1", WorkDir: r.work, AgentName: "Emacs",
			})
			req, _ := http.NewRequest(http.MethodPost, base+"/repo/checkout", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer mat_bot_mode")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("checkout status = %d; body = %s", resp.StatusCode, body)
			}
			// CHE-12616: bot attribution stays, but nothing wires a credential
			// helper or an HTTPS push URL: pushes go through the broker.
			if len(r.cache.params) != 1 || r.cache.params[0].GitIdentity == nil {
				t.Fatalf("broker-routed checkout must keep bot attribution, got %+v", r.cache.params)
			}
			if gi := r.cache.params[0].GitIdentity; gi.CredentialHelperURL != "" || gi.RemoteHTTPSURL != "" {
				t.Fatalf("broker-routed checkout must wire no credential helper or push URL, got %+v", gi)
			}
			if !r.rb.isPinned("https://github.com/acme/demo") {
				t.Fatal("the checkout must pin the broker")
			}
			baseSHA := r.remoteRef(t, "refs/heads/main")

			// A push of the pinned task branch reaches the remote.
			pushGit(t, realGit, r.work, "commit", "--allow-empty", "-m", "task work")
			if err := broker.Push(context.Background(), r.rb.Socket, r.work, io.Discard); err != nil {
				t.Fatalf("push of the pinned branch: %v", err)
			}
			if got, want := r.remoteRef(t, "refs/heads/"+r.branch), pushGit(t, realGit, r.work, "rev-parse", "HEAD"); got != want {
				t.Fatalf("remote %s = %q, want %q", r.branch, got, want)
			}

			// A push of any other branch is refused and the remote is untouched.
			pushGit(t, realGit, r.work, "checkout", "-b", "agent/x/other")
			pushGit(t, realGit, r.work, "commit", "--allow-empty", "-m", "elsewhere")
			if err := broker.Push(context.Background(), r.rb.Socket, r.work, io.Discard); err == nil {
				t.Fatal("push of a branch other than the pinned one must be refused")
			}
			if got := r.remoteRef(t, "refs/heads/agent/x/other"); got != "" {
				t.Fatalf("remote gained refs/heads/agent/x/other at %s", got)
			}
			if got := r.remoteRef(t, "refs/heads/main"); got != baseSHA {
				t.Fatalf("main moved to %s", got)
			}

			// The raw-token credential helper stays refused.
			creq, _ := http.NewRequest(http.MethodPost, base+"/repo/git-credential", strings.NewReader("protocol=https\nhost=github.com\npath=acme/demo.git\n\n"))
			creq.Header.Set("Authorization", "Bearer mat_bot_mode")
			cresp, err := http.DefaultClient.Do(creq)
			if err != nil {
				t.Fatal(err)
			}
			cbody, _ := io.ReadAll(cresp.Body)
			cresp.Body.Close()
			if cresp.StatusCode != http.StatusForbidden || strings.Contains(string(cbody), "ghs_raw_contents_write") {
				t.Fatalf("credential helper = %d %q, want 403 without a token", cresp.StatusCode, cbody)
			}
			if n := calls.Load(); n != 0 {
				t.Fatalf("raw Bot token requested %d times", n)
			}
		})
	}
}

// Without a broker, bot mode wires the credential helper to the port tasks
// actually reach: HealthPort standalone, the task listener in worker mode.
func TestBotCredentialHelperTargetsTaskPortInEachMode(t *testing.T) {
	for _, m := range daemonModes {
		t.Run(m.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := tokenCountingServer(t, &calls)
			d, h, port := newModeDaemon(t, srv.URL, false, m)
			cache := &recordingRepoCache{lookupPath: t.TempDir()}
			d.repoCache = cache
			workDir := t.TempDir()
			d.registerActiveRepoCheckoutTask("mat_bot_mode", botTask(workDir))

			if rec := checkoutVia(t, h, workDir); rec.Code != http.StatusOK {
				t.Fatalf("checkout status = %d; body = %s", rec.Code, rec.Body.String())
			}
			if len(cache.params) != 1 || cache.params[0].GitIdentity == nil {
				t.Fatalf("expected bot identity, got %+v", cache.params)
			}
			want := fmt.Sprintf("http://127.0.0.1:%d/repo/git-credential", port)
			if got := cache.params[0].GitIdentity.CredentialHelperURL; got != want {
				t.Fatalf("credential helper URL = %q, want %q", got, want)
			}
		})
	}
}
