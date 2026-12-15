package broker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain turns off git's background maintenance for every git the tests (and
// the broker under test) spawn. After a fetch git detaches `gc --auto` /
// `maintenance run --auto`, which keeps writing into the repo while t.TempDir
// cleanup removes it ("unlinkat .git: directory not empty").
func TestMain(m *testing.M) {
	for k, v := range map[string]string{
		"GIT_CONFIG_COUNT":   "2",
		"GIT_CONFIG_KEY_0":   "gc.auto",
		"GIT_CONFIG_VALUE_0": "0",
		"GIT_CONFIG_KEY_1":   "maintenance.auto",
		"GIT_CONFIG_VALUE_1": "false",
	} {
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// testPolicy mirrors the server's initial protected-path policy (plan 3.2).
var testPolicy = []string{
	".github/**", "**/AGENTS.md", "**/CLAUDE.md", ".claude/**", ".codex/**", "skills/**", "standards/**",
	".opencodereview/**", "scripts/post-handoff-comment.sh", "scripts/check-handoff-links.sh",
}

// rig is a local bare "GitHub" remote, a bare cache clone of it, and a task
// checkout that borrows the cache's objects through alternates (the A2c
// layout) with a task branch off the base.
type rig struct {
	remote, cache, work, base, branch string
	pin                               Pin
	socket                            string
	gen                               int
	b                                 *Broker // set by tokenRig
}

func newRig(t testing.TB) *rig {
	t.Helper()
	root := t.TempDir()
	r := &rig{
		remote: filepath.Join(root, "remote.git"),
		cache:  filepath.Join(root, "cache.git"),
		work:   filepath.Join(root, "work"),
		branch: "agent/x/task-1",
		socket: filepath.Join(root, "b.sock"),
	}
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "init", "-b", "main")
	for f, body := range map[string]string{"AGENTS.md": "rules\n", ".github/ci.yml": "ci\n", "src/a.go": "package a\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(seed, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-m", "base")
	r.base = git(t, seed, "rev-parse", "HEAD")
	git(t, root, "clone", "--bare", seed, r.remote)
	git(t, root, "clone", "--bare", r.remote, r.cache)
	git(t, root, "clone", "--shared", "--no-checkout", r.cache, r.work)
	git(t, r.work, "checkout", "-b", r.branch, r.base)
	// The sandbox cannot reach the cache's refs; drop the origin the clone made.
	git(t, r.work, "remote", "remove", "origin")
	r.pin = Pin{
		Repo: "42", Ref: "refs/heads/" + r.branch, Base: r.base,
		RemoteURL: r.remote, Objects: filepath.Join(r.cache, "objects"),
		Task: "task-1", Policy: func(context.Context) ([]string, error) { return testPolicy, nil },
	}
	return r
}

// commits adds n commits to the task branch with one git process. Each call
// writes distinct commits, so a second call after a reset forks history.
func (r *rig) commits(t testing.TB, n int) {
	t.Helper()
	r.gen++
	var in strings.Builder
	for i := 0; i < n; i++ {
		from := ""
		if i == 0 {
			from = "from " + git(t, r.work, "rev-parse", "HEAD") + "\n"
		}
		fmt.Fprintf(&in, "commit %s\ncommitter t <t@example.com> %d +0000\ndata <<M\ng%d c%d\nM\n%sM 644 inline f%d.txt\ndata <<F\n%d\nF\n\n", r.pin.Ref, 1700000000+i, r.gen, i, from, i, i)
	}
	cmd := exec.Command("git", "-C", r.work, "fast-import", "--quiet", "--force")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	cmd.Stdin = strings.NewReader(in.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fast-import: %v\n%s", err, out)
	}
	git(t, r.work, "reset", "--hard", "-q", r.pin.Ref)
}

func (r *rig) start(t testing.TB) *Broker {
	t.Helper()
	b, err := New(r.pin, r.socket, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func (r *rig) remoteRef(t testing.TB, ref string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", r.remote, "rev-parse", "--verify", "--quiet", ref)
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

func (r *rig) post(t testing.TB, query string, body io.Reader) (int, string) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", r.socket)
	}}}
	resp, err := c.Post("http://broker/push?"+query, "application/octet-stream", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPushTaskBranch(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.commits(t, 3)
	r.start(t)
	var out bytes.Buffer
	if err := Push(context.Background(), r.socket, r.work, &out); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if got, want := r.remoteRef(t, r.pin.Ref), git(t, r.work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("remote %s = %q, want %q", r.pin.Ref, got, want)
	}
	if got := r.remoteRef(t, "refs/heads/main"); got != r.base {
		t.Fatalf("main moved to %q", got)
	}
}

func TestPushFromSubdirectory(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.commits(t, 1)
	r.start(t)
	sub := filepath.Join(r.work, "deep", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Push(context.Background(), r.socket, sub, io.Discard); err != nil {
		t.Fatalf("Push from subdirectory: %v", err)
	}
	if got, want := r.remoteRef(t, r.pin.Ref), git(t, r.work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("remote %s = %q, want %q", r.pin.Ref, got, want)
	}
}

func TestPushRefusals(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.commits(t, 1)
	r.start(t)
	bundle := func(ref string) []byte {
		if ref != r.pin.Ref {
			git(t, r.work, "branch", "-f", strings.TrimPrefix(ref, "refs/heads/"), "HEAD")
		}
		out, err := exec.Command("git", "-C", r.work, "bundle", "create", "-", ref, "^"+r.base).Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	own, other := bundle(r.pin.Ref), bundle("refs/heads/main2")
	git(t, r.work, "tag", "v1")
	tag, err := exec.Command("git", "-C", r.work, "bundle", "create", "-", "refs/tags/v1", "^"+r.base).Output()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, query string
		body        []byte
		wantCode    int
		touched     string // remote ref that must stay absent
	}{
		{"other branch asked", "ref=refs/heads/main2", other, 403, "refs/heads/main2"},
		{"default branch asked", "ref=refs/heads/main", own, 403, ""},
		{"tag asked", "ref=refs/tags/v1", tag, 403, "refs/tags/v1"},
		{"bundle holds another ref", "ref=" + r.pin.Ref, other, 400, "refs/heads/main2"},
		{"bundle holds a tag", "ref=" + r.pin.Ref, tag, 400, "refs/tags/v1"},
		{"other repository", "ref=" + r.pin.Ref + "&repo=43", own, 403, r.pin.Ref},
		{"empty bundle", "ref=" + r.pin.Ref, []byte("junk"), 400, r.pin.Ref},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body := r.post(t, c.query, bytes.NewReader(c.body))
			if code != c.wantCode {
				t.Fatalf("status %d (%s), want %d", code, body, c.wantCode)
			}
			if c.touched != "" && r.remoteRef(t, c.touched) != "" {
				t.Fatalf("remote gained %s", c.touched)
			}
			if got := r.remoteRef(t, "refs/heads/main"); got != r.base {
				t.Fatalf("main moved to %q", got)
			}
		})
	}
}

func TestPushRejectsNonFastForward(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.commits(t, 1)
	r.start(t)
	if err := Push(context.Background(), r.socket, r.work, io.Discard); err != nil {
		t.Fatal(err)
	}
	first := r.remoteRef(t, r.pin.Ref)
	git(t, r.work, "reset", "--hard", r.base)
	r.commits(t, 2)
	if err := Push(context.Background(), r.socket, r.work, io.Discard); err == nil {
		t.Fatal("a rewrite of the remote branch was pushed without force")
	}
	if got := r.remoteRef(t, r.pin.Ref); got != first {
		t.Fatalf("remote branch moved to %q", got)
	}
}

func TestPushFromWrongBranchOrDetachedHead(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.commits(t, 1)
	r.start(t)
	git(t, r.work, "checkout", "-b", "other")
	if err := Push(context.Background(), r.socket, r.work, io.Discard); err == nil {
		t.Fatal("pushed a branch the broker is not pinned to")
	}
	git(t, r.work, "checkout", "--detach")
	if err := Push(context.Background(), r.socket, r.work, io.Discard); err == nil {
		t.Fatal("pushed from a detached HEAD")
	}
	if got := r.remoteRef(t, "refs/heads/other"); got != "" {
		t.Fatalf("remote gained other: %q", got)
	}
}

func TestSocketIsOwnerOnly(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.start(t)
	fi, err := os.Stat(r.socket)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v, want 0600", fi.Mode().Perm())
	}
}

func TestNewRejectsBadPin(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for name, mut := range map[string]func(*Pin){
		"tag ref":       func(p *Pin) { p.Ref = "refs/tags/v1" },
		"default ref":   func(p *Pin) { p.Ref = "main" },
		"bad ref":       func(p *Pin) { p.Ref = "refs/heads/a..b" },
		"no repo":       func(p *Pin) { p.Repo = "" },
		"no remote":     func(p *Pin) { p.RemoteURL = "" },
		"relative objs": func(p *Pin) { p.Objects = "objects" },
		"no policy":     func(p *Pin) { p.Policy = nil },
	} {
		t.Run(name, func(t *testing.T) {
			p := r.pin
			mut(&p)
			if b, err := New(p, r.socket, nil); err == nil {
				b.Close()
				t.Fatal("New accepted the pin")
			}
		})
	}
}

func TestShim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	fake := filepath.Join(dir, "multica")
	script := "#!/bin/sh\necho \"multica $*\" >> " + log + "\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	realGit := filepath.Join(dir, "realgit")
	if err := os.WriteFile(realGit, []byte("#!/bin/sh\necho \"git $*\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shim, err := WriteShim(t.TempDir(), realGit, fake)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"push", "origin", "HEAD"}, {"status", "-s"}, {"-C", "x", "log"}} {
		if out, err := exec.Command(shim, args...).CombinedOutput(); err != nil {
			t.Fatalf("shim %v: %v %s", args, err, out)
		}
	}
	b, _ := os.ReadFile(log)
	want := "multica git push origin HEAD\ngit status -s\ngit -C x log\n"
	if string(b) != want {
		t.Fatalf("calls:\n%s\nwant:\n%s", b, want)
	}
}

func TestGHShimVersionPassthroughAndTokenRequirement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	fakeMultica := filepath.Join(dir, "multica")
	if err := os.WriteFile(fakeMultica, []byte("#!/bin/sh\necho \"multica $*\" >> "+log+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	realGH := filepath.Join(dir, "realgh")
	if err := os.WriteFile(realGH, []byte("#!/bin/sh\necho \"gh $* token=${GH_TOKEN:-unset}:${GITHUB_TOKEN:-unset}\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shim, err := WriteGHShim(t.TempDir(), realGH, fakeMultica)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(shim, "--version")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GH_TOKEN=ambient-secret", "GITHUB_TOKEN=ambient-secret"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gh --version failed: %v\n%s", err, out)
	}
	// Remote-accessing subcommands must still fail closed when read-token fails.
	cmd2 := exec.Command(shim, "repo", "view", "o/r")
	cmd2.Env = []string{"PATH=/usr/bin:/bin", "GH_TOKEN=ambient-secret", "GITHUB_TOKEN=ambient-secret"}
	if err := cmd2.Run(); err == nil {
		t.Fatal("gh repo view succeeded when read-token failed")
	}
	b, _ := os.ReadFile(log)
	want := "gh --version token=unset:unset\nmultica git read-token --gh-args -- repo view o/r\n"
	if string(b) != want {
		t.Fatalf("calls:\n%s\nwant:\n%s", b, want)
	}
}

// M4: added push latency, p95 at most 5 s for a 100-commit branch.
func TestPushLatency100Commits(t *testing.T) {
	if testing.Short() {
		t.Skip("measurement")
	}
	const runs = 10
	var d []time.Duration
	for i := 0; i < runs; i++ {
		r := newRig(t)
		r.commits(t, 100)
		r.start(t)
		t0 := time.Now()
		if err := Push(context.Background(), r.socket, r.work, io.Discard); err != nil {
			t.Fatal(err)
		}
		d = append(d, time.Since(t0))
	}
	sortDurations(d)
	// Baseline: this host's cost of starting git at all (the push path forks it several times).
	t0 := time.Now()
	_ = exec.Command("git", "--version").Run()
	t.Logf("host load baseline: one `git --version` takes %v; /proc/loadavg %s", time.Since(t0), loadavg())
	p95 := d[(len(d)*95+99)/100-1]
	t.Logf("M4 push of 100 commits: n=%d min=%v p50=%v p95=%v max=%v", len(d), d[0], d[len(d)/2], p95, d[len(d)-1])
	if p95 > 5*time.Second {
		t.Fatalf("p95 %v exceeds 5s", p95)
	}
}

// M3 part: broker memory with 20 concurrent runs, 100 MB at most.
func TestBrokerRSS20Runs(t *testing.T) {
	if testing.Short() || runtime.GOOS != "linux" {
		t.Skip("measurement")
	}
	const n = 20
	rigs := make([]*rig, n)
	for i := range rigs {
		rigs[i] = newRig(t)
		rigs[i].commits(t, 100)
	}
	before := rssBytes(t)
	for _, r := range rigs {
		r.start(t)
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for _, r := range rigs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- Push(context.Background(), r.socket, r.work, io.Discard)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	after := rssBytes(t)
	t.Logf("M3 part: %d brokers, 20 concurrent 100-commit pushes: RSS before=%d after=%d added=%d bytes", n, before, after, after-before)
	if added := after - before; added > 100<<20 {
		t.Fatalf("added RSS %d bytes exceeds 100 MB", added)
	}
}

func rssBytes(t testing.TB) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmRSS:") {
			var kb int64
			fmt.Sscanf(strings.TrimPrefix(l, "VmRSS:"), "%d", &kb)
			return kb << 10
		}
	}
	t.Fatal("no VmRSS")
	return 0
}

func sortDurations(d []time.Duration) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j] < d[j-1]; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

func loadavg() string {
	b, _ := os.ReadFile("/proc/loadavg")
	return strings.TrimSpace(string(b))
}

// TestGitBackgroundMaintenanceIsOff pins TestMain's git config: no test repo
// may get a detached `gc --auto` / `maintenance run --auto` after a fetch, or
// it writes into the temp repo while t.TempDir cleanup removes it.
func TestGitBackgroundMaintenanceIsOff(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	for key, want := range map[string]string{"gc.auto": "0", "maintenance.auto": "false"} {
		if got := git(t, dir, "config", "--get", key); got != want {
			t.Errorf("git config %s = %q, want %q", key, got, want)
		}
	}
}

// Every refusal names its cause, so a caller can tell an unpinned broker from
// a wrong ref and from a GitHub failure behind a token mint.
func TestRefusalsNameTheirCause(t *testing.T) {
	t.Parallel()
	t.Run("unpinned", func(t *testing.T) {
		r, _, _ := unpinnedRig(t, LaunchAuthority{TaskID: "task-1", AllowedRepos: map[string]int64{"o/r": 42}})
		if code, body := r.post(t, "ref="+r.pin.Ref+"&repo=42", strings.NewReader("x")); code != 403 || !strings.Contains(body, "broker_unpinned") {
			t.Fatalf("push: status %d body %q, want 403 broker_unpinned", code, body)
		}
		if code, body := r.pr(t, `{"op":"comment","number":1,"body":"x"}`); code != 403 || !strings.Contains(body, "broker_unpinned") {
			t.Fatalf("pr: status %d body %q, want 403 broker_unpinned", code, body)
		}
		var pin Pin
		err := getJSON(context.Background(), unixClient(r.socket), "http://broker/pin", &pin)
		if err == nil || !strings.Contains(err.Error(), "broker_unpinned") {
			t.Fatalf("client /pin error = %v, want it to name broker_unpinned", err)
		}
		if err := PushWithLease(context.Background(), r.socket, r.work, "", io.Discard); err == nil || !strings.Contains(err.Error(), "broker_unpinned") {
			t.Fatalf("client push error = %v, want it to name broker_unpinned", err)
		}
	})
	t.Run("ref_repo", func(t *testing.T) {
		r, _, _ := tokenRig(t, nil)
		if code, body := r.post(t, "ref=refs/heads/other&repo=42", strings.NewReader("x")); code != 403 || !strings.Contains(body, "wrong_ref") {
			t.Fatalf("status %d body %q, want 403 wrong_ref", code, body)
		}
		if code, body := r.post(t, "ref="+r.pin.Ref+"&repo=7", strings.NewReader("x")); code != 403 || !strings.Contains(body, "wrong_repo") {
			t.Fatalf("status %d body %q, want 403 wrong_repo", code, body)
		}
	})
	t.Run("limit_reset", func(t *testing.T) {
		r, f, _ := tokenRig(t, nil)
		reset := time.Now().Add(20 * time.Minute).UTC().Truncate(time.Second)
		f.mintStatus = 403
		f.mintHeader = map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(reset.Unix())}
		f.mintBody = `{"message":"API rate limit exceeded for installation ID 77."}`
		code, body := r.pr(t, `{"op":"comment","number":1,"body":"x"}`)
		if code != 429 || !strings.Contains(body, "github_rate_limited") || !strings.Contains(body, reset.Format(time.RFC3339)) {
			t.Fatalf("status %d body %q, want 429 github_rate_limited naming reset %s", code, body, reset.Format(time.RFC3339))
		}
	})
	t.Run("retry_after", func(t *testing.T) {
		r, f, _ := tokenRig(t, nil)
		f.mintStatus = 429
		f.mintHeader = map[string]string{"Retry-After": "90"}
		f.mintBody = `{"message":"secondary rate limit"}`
		code, body := r.pr(t, `{"op":"comment","number":1,"body":"x"}`)
		if code != 429 || !strings.Contains(body, "github_rate_limited") || !strings.Contains(body, "90s") {
			t.Fatalf("status %d body %q, want 429 github_rate_limited with the 90s wait", code, body)
		}
	})
	t.Run("perm", func(t *testing.T) {
		r, f, _ := tokenRig(t, nil)
		f.mintStatus = 403
		f.mintBody = `{"message":"Resource not accessible by integration"}`
		code, body := r.pr(t, `{"op":"comment","number":1,"body":"x"}`)
		if code != 403 || !strings.Contains(body, "github_forbidden") || !strings.Contains(body, "Resource not accessible by integration") {
			t.Fatalf("status %d body %q, want 403 github_forbidden with GitHub's message", code, body)
		}
		if strings.Contains(body, "broker_unpinned") || strings.Contains(body, "wrong_ref") {
			t.Fatalf("body %q blames the pin", body)
		}
	})
	t.Run("other", func(t *testing.T) {
		r, f, _ := tokenRig(t, nil)
		f.mintStatus = 500
		f.mintBody = "boom"
		if code, body := r.pr(t, `{"op":"comment","number":1,"body":"x"}`); code != 502 {
			t.Fatalf("status %d body %q, want 502", code, body)
		}
	})
}

// seedRemoteBranch creates ref on the rig's remote at the base commit.
func (r *rig) seedRemoteBranch(t testing.TB, branch string) {
	t.Helper()
	git(t, r.remote, "branch", branch, r.base)
}

// checkoutSibling puts the run's checkout on branch with one new commit.
func (r *rig) checkoutSibling(t testing.TB, branch string) {
	t.Helper()
	git(t, r.work, "checkout", "-q", "-B", branch, r.base)
	if err := os.WriteFile(filepath.Join(r.work, "fix.txt"), []byte(branch+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, r.work, "add", "fix.txt")
	git(t, r.work, "commit", "-q", "-m", "review fix")
}

// A follow-up run on the same issue continues the PR branch an earlier run
// opened, whichever agent made it (CHE-12591).
func TestPushSameIssueSiblingBranch(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sibling := "agent/y/task-2"
	r.seedRemoteBranch(t, sibling)
	r.checkoutSibling(t, sibling)
	r.start(t)
	if err := Push(context.Background(), r.socket, r.work, io.Discard); err != nil {
		t.Fatalf("Push to a same-issue sibling branch: %v", err)
	}
	if got, want := r.remoteRef(t, "refs/heads/"+sibling), git(t, r.work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("remote sibling = %q, want %q", got, want)
	}
	if got := r.remoteRef(t, r.pin.Ref); got != "" {
		t.Fatalf("the run's own branch appeared on the remote: %q", got)
	}
	if got := r.remoteRef(t, "refs/heads/main"); got != r.base {
		t.Fatalf("main moved to %q", got)
	}
}

func TestPushSiblingBranchRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, branch string
		seed         bool
		wantCode     string
	}{
		{"other issue", "agent/x/other-1", true, codeWrongRef},
		{"other issue, same prefix text", "agent/x/task2-1", true, codeWrongRef},
		{"human branch", "feature/task-2", true, codeWrongRef},
		{"sibling not on the remote", "agent/y/task-3", false, codeWrongRef},
		{"nested task key", "agent/y/task-2/deep", true, codeWrongRef},
		{"default branch", "main", false, codeWrongRef},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			if c.seed && c.branch != "main" {
				r.seedRemoteBranch(t, c.branch)
			}
			before := r.remoteRef(t, "refs/heads/"+c.branch)
			r.checkoutSibling(t, c.branch)
			r.start(t)
			err := Push(context.Background(), r.socket, r.work, io.Discard)
			if err == nil {
				t.Fatalf("push to %s was accepted", c.branch)
			}
			if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), c.wantCode) {
				t.Fatalf("push to %s: %v, want 403 %s", c.branch, err, c.wantCode)
			}
			if got := r.remoteRef(t, "refs/heads/"+c.branch); got != before {
				t.Fatalf("remote %s moved from %q to %q", c.branch, before, got)
			}
		})
	}
}

// A sibling branch that moved on is not overwritten: only a fast-forward goes through.
func TestPushSiblingBranchRejectsNonFastForward(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sibling := "agent/y/task-2"
	r.seedRemoteBranch(t, sibling)
	git(t, r.work, "checkout", "-q", "-b", "tmp", r.base)
	if err := os.WriteFile(filepath.Join(r.work, "other.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, r.work, "add", "other.txt")
	git(t, r.work, "commit", "-q", "-m", "elsewhere")
	git(t, r.remote, "fetch", "-q", r.work, "tmp:"+sibling, "--force")
	tip := r.remoteRef(t, "refs/heads/"+sibling)
	r.checkoutSibling(t, sibling+"-local")
	git(t, r.work, "branch", "-m", sibling)
	r.start(t)
	if err := Push(context.Background(), r.socket, r.work, io.Discard); err == nil {
		t.Fatal("a rewrite of the sibling branch was pushed without force")
	}
	if got := r.remoteRef(t, "refs/heads/"+sibling); got != tip {
		t.Fatalf("sibling moved to %q, want %q", got, tip)
	}
}

func TestPushSiblingBranchRefusesLease(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sibling := "agent/y/task-2"
	r.seedRemoteBranch(t, sibling)
	r.checkoutSibling(t, sibling)
	r.start(t)
	err := PushWithLease(context.Background(), r.socket, r.work, r.base, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("a forced replace of a sibling branch: %v, want 403", err)
	}
	if got := r.remoteRef(t, "refs/heads/"+sibling); got != r.base {
		t.Fatalf("sibling moved to %q", got)
	}
}
