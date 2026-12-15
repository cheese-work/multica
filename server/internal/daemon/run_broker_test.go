package daemon

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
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

// CHE-4595 (A4c): the daemon starts the run broker, installs the shims and
// closes the broker at run end.

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func brokerTestConfig(t *testing.T, gh *gatesuite.GitHub) *BrokerConfig {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(gh.Key)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &BrokerConfig{
		AppID: gh.AppID, InstallationID: gh.InstallationID, KeyFile: keyFile, APIBase: gh.URL,
		ReadMarginSec: 7200, // every gh call replaces the previous read token
		RepoIDs:       map[string]int64{"o/r": 42},
	}
}

func TestLoadBrokerConfigRequiresAnExplicitTokenSourceOrKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broker.json")
	if err := os.WriteFile(path, []byte(`{"repo_ids":{"o/r":42}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadBrokerConfig(path)
	if err == nil || !strings.Contains(err.Error(), `token_source to "server"`) || !strings.Contains(err.Error(), `key_file`) {
		t.Fatalf("LoadBrokerConfig error = %v, want both server token_source and local key_file fixes", err)
	}
}

func TestLoadBrokerConfigServerSourceNeedsNoKeyAndRepoIDsAreOptional(t *testing.T) {
	for name, raw := range map[string]string{
		"valid server":         `{"token_source":"server","repo_ids":{"o/r":42}}`,
		"legacy local default": `{"app_id":"1","installation_id":2,"key_file":"app.pem","repo_ids":{"o/r":42}}`,
		"missing repos":        `{"token_source":"server"}`, // repo ids resolve from the server
		"has key":              `{"token_source":"server","key_file":"app.pem","repo_ids":{"o/r":42}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "broker.json")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadBrokerConfig(path)
			if name == "valid server" || name == "legacy local default" || name == "missing repos" {
				wantSource := "server"
				if name == "legacy local default" {
					wantSource = "local"
				}
				if err != nil || cfg == nil || cfg.TokenSource != wantSource {
					t.Fatalf("LoadBrokerConfig = (%+v, %v), want %s source config", cfg, err, wantSource)
				}
				if name != "legacy local default" {
					tokens, err := cfg.tokens(&serverTokenSource{})
					if err != nil || tokens == nil || tokens.Key != nil || tokens.Source == nil {
						t.Fatalf("server config tokens = (%+v, %v), want source without local key", tokens, err)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("LoadBrokerConfig(%s) succeeded, want refusal", raw)
			}
		})
	}
}

func TestCommitAuthorAppSettingAndTokenSourceMatrix(t *testing.T) {
	identity := broker.GitIdentity{Name: "multica-test-app[bot]", Email: "multica-test-app[bot]@users.noreply.github.com"}
	for _, tc := range []struct {
		name     string
		settings string
		source   string
		want     broker.GitIdentity
	}{
		{name: "default off", settings: `{}`, source: "server"},
		{name: "explicit off", settings: `{"commit_author_app":false}`, source: "server"},
		{name: "enabled server", settings: `{"commit_author_app":true}`, source: "server", want: identity},
		{name: "enabled local", settings: `{"commit_author_app":true}`, source: "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &BrokerConfig{TokenSource: tc.source}
			if got := commitAuthorAppIdentity(json.RawMessage(tc.settings), cfg, identity); got != tc.want {
				t.Fatalf("commitAuthorAppIdentity() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// brokerFakeTools puts stand-in git and gh first on PATH and returns the dir.
func brokerFakeTools(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"git": "#!/bin/sh\nexit 0\n", "gh": "#!/bin/sh\necho \"$GH_TOKEN\"\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func buildMultica(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "multica")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "../../cmd/multica").CombinedOutput(); err != nil {
		t.Fatalf("go build multica: %v\n%s", err, out)
	}
	return bin
}

func TestRunBrokerUnchangedWhenOffOrUnconfigured(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	cfg := brokerTestConfig(t, gh)
	for name, c := range map[string]struct {
		mode sandbox.Mode
		cfg  *BrokerConfig
	}{
		"off": {sandbox.ModeOff, cfg}, "audit": {sandbox.ModeAudit, cfg}, "on without config": {sandbox.ModeOn, nil},
	} {
		env := map[string]string{}
		rb, err := applyRunBroker(c.mode, true, c.cfg, nil, Task{}, "", env, quietLog())
		if err != nil || rb != nil || len(env) != 0 {
			t.Errorf("%s: rb=%v err=%v env=%v, want no broker and an untouched env", name, rb, err, env)
		}
		rb.Close() // nil-safe
	}
}

// Without enforced run isolation every run shares the daemon UID, so a broker
// socket is reachable by other runs: no broker, no shims, env untouched. The
// daemon passes Daemon.isolated, derived from the launcher (run_launch_test.go).
func TestRunBrokerRefusedWithoutIsolation(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	env := map[string]string{}
	rb, err := applyRunBroker(sandbox.ModeOn, false, brokerTestConfig(t, gh), nil, Task{}, "", env, quietLog())
	if err != nil || rb != nil || len(env) != 0 {
		t.Fatalf("rb=%v err=%v env=%v, want no broker and an untouched env", rb, err, env)
	}
}

func TestRunBrokerStartsWithoutGH(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "git"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path) // git exists, gh does not

	env := map[string]string{}
	rb, err := applyRunBroker(sandbox.ModeOn, true, brokerTestConfig(t, gh), nil, Task{}, "", env, quietLog())
	if err != nil || rb == nil {
		t.Fatalf("applyRunBroker: rb=%v err=%v, want broker without gh", rb, err)
	}
	defer rb.Close()
	if _, err := os.Stat(filepath.Join(rb.ShimDir, "git")); err != nil {
		t.Fatalf("git shim must exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rb.ShimDir, "gh")); !os.IsNotExist(err) {
		t.Fatalf("gh shim must not exist without a real gh binary, stat err=%v", err)
	}
}

// A fake agent runs gh through the shims the daemon installed. The broker
// starts in unpinned read-only mode at launch, then pins on the first owned
// checkout. The first read token is revoked by the refresh; run end revokes the
// rest.
func TestRunBrokerFakeAgentGHRefreshAndRevoke(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	cfg := brokerTestConfig(t, gh)
	brokerFakeTools(t)
	mc := buildMultica(t)
	multicaExe = func() (string, error) { return mc, nil }
	t.Cleanup(func() { multicaExe = os.Executable })

	env := map[string]string{}
	rb, err := applyRunBroker(sandbox.ModeOn, true, cfg, nil, Task{ID: "t1"}, "", env, quietLog())
	if err != nil || rb == nil {
		t.Fatalf("applyRunBroker: rb=%v err=%v", rb, err)
	}
	defer rb.Close()
	if !strings.HasPrefix(env["PATH"], rb.ShimDir+":") || env["MULTICA_BROKER_SOCKET"] != rb.Socket {
		t.Fatalf("env must lead PATH with the shims and name the socket: PATH=%q socket=%q", env["PATH"], env["MULTICA_BROKER_SOCKET"])
	}
	if _, err := os.Stat(rb.Socket); err != nil {
		t.Fatalf("broker must listen in unpinned read-only mode before the first checkout: %v", err)
	}
	if rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("broker must not be pinned before the first checkout")
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", rb.Socket)
	}}}
	if resp, err := hc.Get("http://broker/pin"); err != nil {
		t.Fatalf("GET /pin: %v", err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /pin before checkout = %d, want 403", resp.StatusCode)
		}
	}
	if err := rb.start(brokerCheckout{TaskID: "t1", RepoURL: "https://github.com/o/r.git", Branch: "agent/x/t1",
		Base: strings.Repeat("a", 40), Objects: t.TempDir(), Bases: []string{"main"},
		Policy: func(context.Context) ([]string, error) { return []string{"AGENTS.md"}, nil }}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("broker must be pinned after first owned checkout")
	}

	agent := filepath.Join(t.TempDir(), "agent")
	os.WriteFile(agent, []byte("#!/bin/sh\ngh pr view 1\ngh pr view 2\n"), 0o755)
	cmd := exec.Command(agent)
	cmd.Env = []string{"HOME=" + t.TempDir(), "GH_TOKEN=ambient", "GITHUB_TOKEN=ambient"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("agent: %v\n%s", err, out)
	}
	seen := strings.Fields(string(out))
	if len(seen) != 2 || seen[0] == seen[1] || strings.Contains(string(out), "ambient") {
		t.Fatalf("gh saw %d tokens, want two distinct broker tokens and never the ambient one", len(seen))
	}
	if seen[0] != gh.Token(1) || seen[1] != gh.Token(2) {
		t.Fatal("gh must see mint 1 then mint 2")
	}
	if u := gh.Unrevoked(); len(u) != 1 || u[0] != 2 {
		t.Fatalf("after the refresh only mint 2 may be live, live=%v", u)
	}
	rb.Close()
	gh.AssertClean(t, 42, gatesuite.ReadPerms)
	if _, err := os.Stat(rb.Socket); err == nil {
		t.Fatal("run end must remove the socket")
	}
}

func TestRunBrokerStartRefusals(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	brokerFakeTools(t)
	rb, err := applyRunBroker(sandbox.ModeOn, true, brokerTestConfig(t, gh), nil, Task{ID: "t1"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()
	base := brokerCheckout{TaskID: "t1", Branch: "agent/x/t1", Base: strings.Repeat("a", 40), Objects: t.TempDir(),
		Bases: []string{"main"}, Policy: func(context.Context) ([]string, error) { return []string{"x"}, nil }}
	for name, url := range map[string]string{"repository with no ID": "https://github.com/o/other.git", "not github": "https://example.com/o/r.git"} {
		c := base
		c.RepoURL = url
		if err := rb.start(c); err == nil {
			t.Errorf("%s: start must fail", name)
		}
	}
	if rb.isPinned("https://github.com/o/r.git") {
		t.Error("a refused start must leave the broker unpinned")
	}
}

// A project with two attached repositories: the run pins each at its own first
// owned checkout, so a push or PR for the second one is authorized. A repository
// outside the launch set stays unpinned (CHE-12870).
func TestRunBrokerPinsEveryAllowedRepository(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42, "o/s": 43}})
	brokerFakeTools(t)
	cfg := brokerTestConfig(t, gh)
	cfg.RepoIDs = map[string]int64{"o/r": 42, "o/s": 43}
	rb, err := applyRunBroker(sandbox.ModeOn, true, cfg, nil, Task{ID: "t1"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()
	c := brokerCheckout{TaskID: "t1", Branch: "agent/x/t1", Base: strings.Repeat("a", 40), Objects: t.TempDir(),
		Bases: []string{"main"}, Policy: func(context.Context) ([]string, error) { return []string{"x"}, nil }}
	first, second, outside := "https://github.com/o/r.git", "https://github.com/o/s.git", "https://github.com/o/z.git"
	for _, url := range []string{first, second} {
		c.RepoURL = url
		if err := rb.start(c); err != nil {
			t.Fatalf("start %s: %v", url, err)
		}
		if !rb.isPinned(url) {
			t.Fatalf("%s must be pinned after its first owned checkout", url)
		}
	}
	c.RepoURL = outside
	if err := rb.start(c); err == nil || rb.isPinned(outside) {
		t.Fatalf("a repository outside the launch set must stay unpinned (err=%v)", err)
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", rb.Socket)
	}}}
	for slug, want := range map[string]string{"": "42", "o/r": "42", "o/s": "43"} {
		var pin broker.Pin
		resp, err := hc.Get("http://broker/pin?slug=" + slug)
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewDecoder(resp.Body).Decode(&pin)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || pin.Repo != want {
			t.Fatalf("GET /pin?slug=%s = %d repo %q (err %v), want repo %s", slug, resp.StatusCode, pin.Repo, err, want)
		}
	}
	if resp, err := hc.Get("http://broker/pin?slug=o/z"); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /pin for an unpinned repository: %v %v, want 403", resp, err)
	}
}

type fixedBare struct {
	repoCacheBackend
	bare string
}

func (f fixedBare) BarePath(string, string) string { return f.bare }

// The checkout hook builds the pin from the real checkout: default branch from
// the cache, base from the worktree HEAD, objects from the cache.
func TestStartRunBrokerFromCheckout(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42, "o/other": 43}})
	realGit := "/usr/bin/git" // not PATH's git: a host wrapper may need credentials
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	brokerFakeTools(t)
	root := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	bare, work := filepath.Join(root, "cache.git"), filepath.Join(root, "work")
	run(root, "init", "--bare", "-b", "main", bare)
	run(root, "clone", bare, work)
	run(work, "commit", "--allow-empty", "-m", "base")
	run(work, "push", "origin", "main")
	run(work, "checkout", "-b", "agent/x/t1")

	rb, err := applyRunBroker(sandbox.ModeOn, true, brokerTestConfig(t, gh), nil, Task{ID: "t1"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()
	t.Setenv("PATH", filepath.Dir(realGit)) // gitOut finds the real git
	d := &Daemon{logger: quietLog(), client: &Client{}, repoCache: fixedBare{bare: bare}}
	task := activeRepoCheckoutTask{TaskID: "t1", Broker: rb}
	req := repoCheckoutRequest{URL: "https://github.com/o/r.git", WorkspaceID: "w", TaskID: "t1"}

	_ = d.startRunBroker(context.Background(), task, req, &repocache.WorktreeResult{Path: work, BranchName: ""})
	if rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("a checkout with no branch must not pin the broker")
	}
	// A checkout kept for local work on a branch this task does not own must
	// grant no authority over that branch.
	_ = d.startRunBroker(context.Background(), task, req, &repocache.WorktreeResult{Path: work, BranchName: "someone/elses", Kept: repocache.KeptLocalWork})
	if rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("a kept foreign branch must not pin the broker")
	}
	// Nor may a kept branch of another issue, a default branch or a non-task name.
	owned := activeRepoCheckoutTask{TaskID: "t1", Broker: rb, IssueIdentifier: "CHE-1"}
	ownedReq := repoCheckoutRequest{URL: req.URL, WorkspaceID: "w", TaskID: "t1", AgentName: "X"}
	for _, branch := range []string{"agent/x/che-2-old", "agent/x/che-10-old", "main", "feature/che-1-old", "agent/x/che-1-", "agent/x/che-1-a/b"} {
		_ = d.startRunBroker(context.Background(), owned, ownedReq, &repocache.WorktreeResult{Path: work, BranchName: branch, Kept: repocache.KeptLocalWork})
		if rb.isPinned("https://github.com/o/r.git") {
			t.Fatalf("kept branch %q must not pin the broker for agent x on CHE-1", branch)
		}
	}
	_ = d.startRunBroker(context.Background(), task, req, &repocache.WorktreeResult{Path: work, BranchName: "agent/x/t1", Kept: repocache.KeptTaskBranch})
	if !rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("broker must be pinned after an owned checkout")
	}
	// A later owned checkout on a second valid repo must not replace the first pin.
	req2 := repoCheckoutRequest{URL: "https://github.com/o/other.git", WorkspaceID: "w", TaskID: "t1"}
	_ = d.startRunBroker(context.Background(), task, req2, &repocache.WorktreeResult{Path: work, BranchName: "agent/x/t1", Kept: repocache.KeptTaskBranch})
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", rb.Socket)
	}}}
	resp, err := hc.Get("http://broker/pin")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got broker.Pin
	if derr := json.NewDecoder(resp.Body).Decode(&got); derr != nil || got.Repo != "42" {
		t.Fatalf("pin after later checkout = (%+v, status=%d, err=%v), want repo 42 preserved", got, resp.StatusCode, derr)
	}
	_ = d.startRunBroker(context.Background(), activeRepoCheckoutTask{TaskID: "t1"}, req, &repocache.WorktreeResult{Path: work, BranchName: "agent/x/t1"}) // no broker: no-op
}

type countingAuthority struct{ n atomic.Int32 }

func (a *countingAuthority) Authorize(context.Context, string, string) (string, error) {
	a.n.Add(1)
	return "op-1", nil
}
func (a *countingAuthority) Complete(context.Context, string, string) error { return nil }

// A fence before the first checkout, for instance a downgrade whose server
// fence failed, must still bind the broker the checkout pins later: the
// restriction is a fact about the run, not about a checkout that existed then.
func TestRunBrokerFenceBeforeFirstCheckoutBindsTheLaterBroker(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	brokerFakeTools(t)
	rb, err := applyRunBroker(sandbox.ModeOn, true, brokerTestConfig(t, gh), nil, Task{ID: "t1"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()

	rb.Fence() // no broker yet: the server fence failed before the first checkout
	auth := &countingAuthority{}
	if err := rb.start(brokerCheckout{TaskID: "t1", RepoURL: "https://github.com/o/r.git", Branch: "agent/x/t1",
		Base: strings.Repeat("a", 40), Objects: t.TempDir(), Bases: []string{"main"},
		Policy:    func(context.Context) ([]string, error) { return []string{"AGENTS.md"}, nil },
		Elevation: &broker.Elevation{Authority: auth, Scope: "repo_write:42", ReportFor: 100 * time.Millisecond}}); err != nil {
		t.Fatalf("start: %v", err)
	}

	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", rb.Socket)
	}}}
	resp, err := hc.Post("http://broker/pr", "application/json", strings.NewReader(`{"op":"comment","number":1,"body":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("elevated PR operation answered %d on a run fenced before its checkout, want 403", resp.StatusCode)
	}
	if n := auth.n.Load(); n != 0 {
		t.Fatalf("%d operations authorized on a fenced run", n)
	}
}

// A follow-up run reuses the checkout an earlier run of the same issue left on
// its own task branch, with commits not pushed yet. The checkout is kept, and
// the broker pins that branch so the run can push and edit its PR.
func TestStartRunBrokerRepinsKeptCheckoutOfSameIssue(t *testing.T) {
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}})
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	brokerFakeTools(t)
	root := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	bare, work := filepath.Join(root, "cache.git"), filepath.Join(root, "work")
	run(root, "init", "--bare", "-b", "main", bare)
	run(root, "clone", bare, work)
	run(work, "commit", "--allow-empty", "-m", "base")
	run(work, "push", "origin", "main")
	const earlier = "agent/another-agent/che-12192-8a05271d0ea3" // a different agent's branch for the same issue
	run(work, "checkout", "-b", earlier)
	run(work, "commit", "--allow-empty", "-m", "unpushed work")

	rb, err := applyRunBroker(sandbox.ModeOn, true, brokerTestConfig(t, gh), nil, Task{ID: "t2"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()
	t.Setenv("PATH", filepath.Dir(realGit))
	d := &Daemon{logger: quietLog(), client: &Client{}, repoCache: fixedBare{bare: bare}}
	task := activeRepoCheckoutTask{TaskID: "t2", Broker: rb, IssueIdentifier: "CHE-12192"}
	req := repoCheckoutRequest{URL: "https://github.com/o/r.git", WorkspaceID: "w", TaskID: "t2", AgentName: "E5 Engineer"}
	_ = d.startRunBroker(context.Background(), task, req, &repocache.WorktreeResult{Path: work, BranchName: earlier, Kept: repocache.KeptLocalWork})
	if !rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("a kept checkout on an earlier task branch of the same issue must pin the broker")
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", rb.Socket)
	}}}
	resp, err := hc.Get("http://broker/pin")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got broker.Pin
	if derr := json.NewDecoder(resp.Body).Decode(&got); derr != nil || got.Ref != "refs/heads/"+earlier {
		t.Fatalf("pin = (%+v, err=%v), want ref refs/heads/%s", got, derr, earlier)
	}
}

// A follow-up run continues another agent's task branch of the same issue, and
// the pinned broker pushes it in place: a fast-forward and then a
// --force-with-lease rewrite both reach the remote branch (CHE-12264). The
// push goes through the real broker and the shim client against a fake GitHub
// git remote.
func TestFollowUpRunPushesExistingSameIssueBranchThroughBroker(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	t.Setenv("PATH", filepath.Dir(realGit)+":"+os.Getenv("PATH")) // the fake remote serves git over HTTP with the real git
	remoteRoot := t.TempDir()
	remote := gatesuite.NewBareRepo(t, remoteRoot, "o/r")
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}, Remote: remoteRoot})
	brokerFakeTools(t)
	root := t.TempDir()
	run := func(dir string, args ...string) string {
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
	remoteTip := func(branch string) string {
		t.Helper()
		return run(remote, "rev-parse", "--verify", "refs/heads/"+branch)
	}

	// The remote holds main and an earlier run's pushed task branch (the open
	// PR's head), written by a different agent.
	const earlier = "agent/another-agent/che-12264-8a05271d0ea3"
	seed := filepath.Join(root, "seed")
	run(root, "init", "-b", "main", seed)
	run(seed, "commit", "--allow-empty", "-m", "base")
	run(seed, "checkout", "-b", earlier)
	run(seed, "commit", "--allow-empty", "-m", "earlier run")
	run(seed, "push", remote, "main", earlier)

	// The daemon's repo cache mirrors origin; the run's checkout is the PR branch.
	bare, work := filepath.Join(root, "cache.git"), filepath.Join(root, "work")
	run(root, "clone", "--bare", remote, bare)
	run(bare, "fetch", remote, "+refs/heads/*:refs/remotes/origin/*")
	run(root, "clone", "--shared", "--no-checkout", bare, work)
	run(work, "checkout", "-b", earlier, "origin/"+earlier)
	run(work, "remote", "remove", "origin")

	patterns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string][]string{"patterns": {"AGENTS.md"}})
	}))
	defer patterns.Close()

	rb, err := applyRunBroker(sandbox.ModeOn, true, brokerTestConfig(t, gh), nil, Task{ID: "t3"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()
	// Broker git runs with this process's environment: real git, and the
	// GitHub URL of the repository served by the fake remote.
	t.Setenv("PATH", filepath.Dir(realGit))
	t.Setenv("NO_PROXY", "127.0.0.1") // the fake remote is on loopback; a host proxy must not intercept it
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'url."+gh.GitURL("o/r")+".insteadOf'='https://github.com/o/r.git'")
	d := &Daemon{logger: quietLog(), client: NewClient(patterns.URL), repoCache: fixedBare{bare: bare}}
	task := activeRepoCheckoutTask{TaskID: "t3", Broker: rb, IssueIdentifier: "CHE-12264"}
	req := repoCheckoutRequest{URL: "https://github.com/o/r.git", WorkspaceID: "w", TaskID: "t3", AgentName: "E5 Engineer"}
	if err := d.startRunBroker(context.Background(), task, req, &repocache.WorktreeResult{Path: work, BranchName: earlier, Kept: repocache.KeptLocalWork}); err != nil {
		t.Fatal(err)
	}
	if !rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("a checkout of another agent's branch of the same issue must pin the broker")
	}

	run(work, "commit", "--allow-empty", "-m", "follow-up work")
	followUp := run(work, "rev-parse", "HEAD")

	ctx := context.Background()
	// A plain push fast-forwards the existing PR branch in place.
	if err := broker.PushWithLease(ctx, rb.Socket, work, "", io.Discard); err != nil {
		t.Fatalf("push: %v (calls %v)", err, gh.Calls())
	}
	if got := remoteTip(earlier); got != followUp {
		t.Fatalf("remote %s = %s after push, want %s", earlier, got, followUp)
	}

	// After a rebase-style rewrite, a plain push is refused and --force-with-lease replaces the tip.
	run(work, "reset", "--hard", "HEAD~1")
	run(work, "commit", "--allow-empty", "-m", "rewritten follow-up work")
	rewritten := run(work, "rev-parse", "HEAD")
	if err := broker.PushWithLease(ctx, rb.Socket, work, "", io.Discard); err == nil {
		t.Fatal("a non-fast-forward push without a lease must be refused")
	}
	if got := remoteTip(earlier); got != followUp {
		t.Fatalf("remote %s = %s after a refused push, want %s", earlier, got, followUp)
	}
	if err := broker.PushWithLease(ctx, rb.Socket, work, followUp, io.Discard); err != nil {
		t.Fatalf("push --force-with-lease: %v", err)
	}
	if got := remoteTip(earlier); got != rewritten {
		t.Fatalf("remote %s = %s after leased push, want %s", earlier, got, rewritten)
	}
	if got, want := run(remote, "rev-parse", "refs/heads/main"), run(seed, "rev-parse", "main"); got != want {
		t.Fatalf("main moved to %s, want %s", got, want)
	}
}

// A follow-up run can open a kept checkout whose HEAD holds commits only the
// checkout has: an earlier run committed them but its push never landed, so
// the repo cache lacks them. The broker's pinned base must still be a commit
// the cache holds (the merge-base with the default branch). Pinning the
// unpushed HEAD as the base made every push fail: an empty bundle on the first
// try, then "receipt: fatal: bad object <base>" once the run added a commit.
func TestStartRunBrokerPinsCachedBaseWhenKeptHeadIsUnpushed(t *testing.T) {
	realGit := "/usr/bin/git"
	if _, err := os.Stat(realGit); err != nil {
		t.Skip("no /usr/bin/git")
	}
	t.Setenv("PATH", filepath.Dir(realGit)+":"+os.Getenv("PATH"))
	remoteRoot := t.TempDir()
	remote := gatesuite.NewBareRepo(t, remoteRoot, "o/r")
	gh := gatesuite.NewGitHub(t, gatesuite.GitHubOptions{Repos: map[string]int64{"o/r": 42}, Remote: remoteRoot})
	brokerFakeTools(t)
	root := t.TempDir()
	run := func(dir string, args ...string) string {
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
	const branch = "agent/e5-engineer/che-12747-3925ba382a10"
	seed := filepath.Join(root, "seed")
	run(root, "init", "-b", "main", seed)
	run(seed, "commit", "--allow-empty", "-m", "base")
	run(seed, "checkout", "-b", branch)
	run(seed, "commit", "--allow-empty", "-m", "pushed work")
	run(seed, "push", remote, "main", branch)
	mainTip := run(seed, "rev-parse", "main")

	// The cache mirrors origin; the checkout then gains a local-only commit.
	bare, work := filepath.Join(root, "cache.git"), filepath.Join(root, "work")
	run(root, "clone", "--bare", remote, bare)
	run(bare, "fetch", remote, "+refs/heads/*:refs/remotes/origin/*")
	run(root, "clone", "--shared", "--no-checkout", bare, work)
	run(work, "checkout", "-b", branch, "origin/"+branch)
	run(work, "remote", "remove", "origin")
	run(work, "commit", "--allow-empty", "-m", "unpushed work from an earlier run")

	patterns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string][]string{"patterns": {"AGENTS.md"}})
	}))
	defer patterns.Close()
	rb, err := applyRunBroker(sandbox.ModeOn, true, brokerTestConfig(t, gh), nil, Task{ID: "t4"}, "", map[string]string{}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer rb.Close()
	t.Setenv("PATH", filepath.Dir(realGit))
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'url."+gh.GitURL("o/r")+".insteadOf'='https://github.com/o/r.git'")
	d := &Daemon{logger: quietLog(), client: NewClient(patterns.URL), repoCache: fixedBare{bare: bare}}
	task := activeRepoCheckoutTask{TaskID: "t4", Broker: rb, IssueIdentifier: "CHE-12747"}
	req := repoCheckoutRequest{URL: "https://github.com/o/r.git", WorkspaceID: "w", TaskID: "t4", AgentName: "E5 Engineer"}
	if err := d.startRunBroker(context.Background(), task, req, &repocache.WorktreeResult{Path: work, BranchName: branch, Kept: repocache.KeptLocalWork}); err != nil {
		t.Fatal(err)
	}
	if !rb.isPinned("https://github.com/o/r.git") {
		t.Fatal("a kept checkout on the same issue's task branch must pin the broker")
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", rb.Socket)
	}}}
	resp, err := hc.Get("http://broker/pin")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got broker.Pin
	if derr := json.NewDecoder(resp.Body).Decode(&got); derr != nil {
		t.Fatal(derr)
	}
	if got.Base != mainTip {
		t.Fatalf("pinned base = %s, want the default-branch merge-base %s (not the unpushed HEAD)", got.Base, mainTip)
	}

	run(work, "commit", "--allow-empty", "-m", "new work")
	head := run(work, "rev-parse", "HEAD")
	if err := broker.PushWithLease(context.Background(), rb.Socket, work, "", io.Discard); err != nil {
		t.Fatalf("push: %v (calls %v)", err, gh.Calls())
	}
	if tip := run(remote, "rev-parse", "--verify", "refs/heads/"+branch); tip != head {
		t.Fatalf("remote %s = %s after push, want %s", branch, tip, head)
	}
}
