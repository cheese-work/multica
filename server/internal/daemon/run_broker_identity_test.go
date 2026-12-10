package daemon

import (
	"context"
	"encoding/json"
	"io"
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
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

// identityBrokerFixture is a server-token broker run plus a plain git checkout
// with no identity file, as a checkout kept from a broker-off run looks.
func identityBrokerFixture(t *testing.T, tokenStatus int, onMint ...func(map[string]any)) (d *Daemon, rb *runBroker, checkout string, req repoCheckoutRequest, tokenCalls *atomic.Int32) {
	t.Helper()
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	brokerFakeTools(t)
	checkout = t.TempDir()
	if out, err := exec.Command(realGit, "init", "-q", checkout).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	tokenCalls = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/github/token") {
			http.NotFound(w, r)
			return
		}
		tokenCalls.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, f := range onMint {
			f(body)
		}
		if tokenStatus != http.StatusOK {
			http.Error(w, "API rate limit exceeded", tokenStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "ghs_tok", "expires_at": time.Now().Add(time.Hour).UTC(), "bot_login": "multica-test-app[bot]",
		})
	}))
	t.Cleanup(srv.Close)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(gh.Close)

	const ws = "ws-identity"
	cfg := &BrokerConfig{TokenSource: "server", APIBase: gh.URL, RepoIDs: map[string]int64{"o/r": 42}}
	d = &Daemon{
		cfg:          Config{SandboxMode: sandbox.ModeOn, Broker: cfg},
		sandboxState: daemonSandboxStateForMode(sandbox.ModeOn, Config{Broker: cfg}, true),
		client:       NewClient(srv.URL),
		logger:       quietLog(),
		workspaces:   map[string]*workspaceState{ws: {settings: json.RawMessage(`{"commit_author_app":true}`)}},
	}
	task := Task{ID: "t1", WorkspaceID: ws, RemoteMCPDaemonToken: "daemon-tok"}
	var err error
	rb, err = applyRunBroker(sandbox.ModeOn, true, cfg, d.brokerTokenSource(task), task, t.TempDir(), map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rb.Close)
	t.Setenv("PATH", filepath.Dir(realGit)) // the identity writer runs real git, not the fake one
	req = repoCheckoutRequest{URL: "https://github.com/o/r.git", WorkspaceID: ws, TaskID: "t1"}
	return d, rb, checkout, req, tokenCalls
}

// A checkout kept for local work skips the pin, but the commit identity is not
// authority: it must still be written, or `git commit` fails with no email.
func TestStartRunBrokerKeptLocalWorkGetsIdentity(t *testing.T) {
	d, rb, checkout, req, _ := identityBrokerFixture(t, http.StatusOK)
	res := &repocache.WorktreeResult{Path: checkout, BranchName: "agent/x/t1", Kept: repocache.KeptLocalWork}
	if err := d.startRunBroker(t.Context(), activeRepoCheckoutTask{TaskID: "t1", Broker: rb}, req, res); err != nil {
		t.Fatal(err)
	}
	if rb.isPinned() {
		t.Fatal("a checkout kept for local work must not pin the broker")
	}
	cfg, err := os.ReadFile(filepath.Join(checkout, ".git", "multica-identity.config"))
	if err != nil || !strings.Contains(string(cfg), "multica-test-app[bot]") {
		t.Fatalf("identity file = %q, err %v; want the App identity", cfg, err)
	}
}

// A failed identity fetch (for example a GitHub rate limit) fails the checkout
// but must leave the run's broker socket in place: the run still has
// MULTICA_BROKER_SOCKET set, and a removed socket reads as "broker unreachable".
func TestStartRunBrokerIdentityFailureKeepsSocket(t *testing.T) {
	d, rb, checkout, req, calls := identityBrokerFixture(t, http.StatusForbidden)
	res := &repocache.WorktreeResult{Path: checkout, BranchName: "agent/x/t1"}
	err := d.startRunBroker(t.Context(), activeRepoCheckoutTask{TaskID: "t1", Broker: rb}, req, res)
	if err == nil || calls.Load() == 0 {
		t.Fatalf("err = %v after %d token calls, want an identity error", err, calls.Load())
	}
	if rb.isPinned() {
		t.Fatal("a failed identity fetch must not pin the broker")
	}
	if _, serr := os.Stat(rb.Socket); serr != nil {
		t.Fatalf("broker socket after identity failure: %v", serr)
	}
}

// A run that was pinned by an earlier checkout must lose its push authority
// when a later checkout cannot resolve the App identity, while the socket
// stays usable for read-only calls.
func TestStartRunBrokerIdentityFailureUnpinsPinnedBroker(t *testing.T) {
	d, rb, checkout, req, calls := identityBrokerFixture(t, http.StatusForbidden)
	if err := rb.start(brokerCheckout{
		TaskID: "t1", RepoURL: req.URL, Branch: "agent/x/t1", Base: "0123456789abcdef0123456789abcdef01234567",
		LaunchPath: checkout, Objects: filepath.Join(checkout, ".git", "objects"), Bases: []string{"main"},
	}); err != nil || !rb.isPinned() {
		t.Fatalf("setup pin: err %v, pinned %v", err, rb.isPinned())
	}
	res := &repocache.WorktreeResult{Path: checkout, BranchName: "agent/x/t2"}
	if err := d.startRunBroker(t.Context(), activeRepoCheckoutTask{TaskID: "t1", Broker: rb}, req, res); err == nil || calls.Load() == 0 {
		t.Fatalf("err = %v after %d token calls, want an identity error", err, calls.Load())
	}
	if rb.isPinned() || rb.b.IsPinned() {
		t.Fatal("identity failure left push authority pinned")
	}
	if _, err := os.Stat(rb.Socket); err != nil {
		t.Fatalf("broker socket after identity failure: %v", err)
	}
	if err := broker.Push(context.Background(), rb.Socket, checkout, io.Discard); err == nil {
		t.Fatal("push was accepted after identity failure")
	}
}

// The state a run reports to the server must not say the broker is ready once
// the run's socket is gone.
func TestRunBrokerSandboxStateFollowsSocket(t *testing.T) {
	var sent []string
	d, rb, _, req, _ := identityBrokerFixture(t, http.StatusOK, func(body map[string]any) {
		sb, _ := body["daemon_sandbox"].(map[string]any)
		sent = append(sent, sb["broker"].(string))
	})
	src, ok := rb.tokens.Source.(*serverTokenSource)
	if !ok {
		t.Fatal("run broker does not use the server token source")
	}
	src.setLaunchPath(t.TempDir())
	if _, _, _, err := src.Mint(t.Context(), 42, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(rb.Socket); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := src.Mint(t.Context(), 42, nil); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 || sent[0] != "ready" || sent[1] == "ready" {
		t.Fatalf("broker state sent with socket present then removed = %v, want [ready, not ready]", sent)
	}
	_ = d
	_ = req
}
