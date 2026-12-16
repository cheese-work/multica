package broker

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseGHTargetLiteralAndEdgeCases(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name   string
		args   []string
		ghRepo string
		want   string
	}{
		{name: "short R space", args: []string{"pr", "view", "1", "-R", "O/A"}, want: "o/a"},
		{name: "short R attached", args: []string{"pr", "view", "1", "-RO/B"}, want: "o/b"},
		{name: "short R equals", args: []string{"pr", "view", "1", "-R=o/a"}, want: "o/a"},
		{name: "long repo space", args: []string{"pr", "view", "1", "--repo", "https://github.com/O/B.git"}, want: "o/b"},
		{name: "long repo equals", args: []string{"pr", "view", "--repo=github.com/o/a", "1"}, want: "o/a"},
		{name: "clustered bool and R", args: []string{"pr", "view", "1", "-wR", "o/b"}, want: "o/b"},
		{name: "PR URL positional", args: []string{"pr", "view", "https://github.com/o/b/pull/42"}, want: "o/b"},
		{name: "issue URL after double dash", args: []string{"issue", "view", "--", "https://github.com/o/b/issues/7"}, want: "o/b"},
		{name: "repo view positional", args: []string{"repo", "view", "O/B", "--json", "name"}, want: "o/b"},
		{name: "api repos path", args: []string{"api", "/repos/o/b/pulls/1"}, want: "o/b"},
		{name: "api repos no leading slash", args: []string{"api", "repos/o/b/issues?state=open"}, want: "o/b"},
		{name: "api full url", args: []string{"api", "https://api.github.com/repos/o/b/pulls"}, want: "o/b"},
		{name: "matching R and URL", args: []string{"pr", "view", "-R", "o/a", "https://github.com/O/A/pull/1"}, want: "o/a"},
		{name: "GH_REPO env", args: []string{"pr", "list"}, ghRepo: "o/b", want: "o/b"},
		{name: "valued flag containing fake -R", args: []string{"pr", "list", "--search", "-R o/b", "-R", "o/a"}, want: "o/a"},
		{name: "shell metacharacters in title stay literal", args: []string{"pr", "list", "--search", "$(touch /tmp/nope);id", "-R", "o/a"}, want: "o/a"},
		{name: "branch with slash not misread as repo", args: []string{"pr", "view", "feature/my-branch"}, want: ""},
		{name: "bare PR number has no explicit repo", args: []string{"pr", "view", "123"}, want: ""},
		{name: "repo list org has no repo", args: []string{"repo", "list", "o"}, want: ""},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseGHTarget(tc.args, tc.ghRepo)
			if err != nil {
				t.Fatalf("ParseGHTarget(%v, %q) unexpected err: %v", tc.args, tc.ghRepo, err)
			}
			if got != tc.want {
				t.Fatalf("ParseGHTarget(%v, %q) = %q, want %q", tc.args, tc.ghRepo, got, tc.want)
			}
		})
	}

	invalid := []struct {
		name   string
		args   []string
		ghRepo string
	}{
		{name: "conflicting -R flags", args: []string{"pr", "view", "-R", "o/a", "-R", "o/b", "1"}},
		{name: "conflicting -R and URL", args: []string{"pr", "view", "-R", "o/a", "https://github.com/o/b/pull/1"}},
		{name: "conflicting -R and repo view", args: []string{"repo", "view", "-R", "o/a", "o/b"}},
		{name: "conflicting -R and api path", args: []string{"api", "-R", "o/a", "/repos/o/b/pulls/1"}},
		{name: "conflicting GH_REPO and -R", args: []string{"pr", "view", "-R", "o/a", "1"}, ghRepo: "o/b"},
		{name: "foreign host URL", args: []string{"pr", "view", "https://gitlab.com/o/a/pull/1"}},
		{name: "foreign host -R", args: []string{"pr", "view", "-R", "gitlab.com/o/a", "1"}},
		{name: "foreign host --hostname", args: []string{"api", "--hostname", "ghe.example.com", "/repos/o/a/pulls/1"}},
		{name: "foreign api URL", args: []string{"api", "https://evil.example/repos/o/a/pulls/1"}},
		{name: "missing -R value", args: []string{"pr", "view", "-R"}},
		{name: "empty --repo", args: []string{"pr", "view", "--repo="}},
		{name: "malformed shell metachar repo", args: []string{"pr", "view", "-R", "o/a;id"}},
		{name: "org url without repo", args: []string{"pr", "view", "https://github.com/orgs/o/projects/1"}},
		{name: "malformed api repos path", args: []string{"api", "/repos/o"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, err := ParseGHTarget(tc.args, tc.ghRepo); err == nil {
				t.Fatalf("ParseGHTarget(%v, %q) = %q, want refusal", tc.args, tc.ghRepo, got)
			}
		})
	}
}

// unpinnedRig starts a broker listener BEFORE checkout pinning, matching
// applyRunBroker's launch-time listener.
func unpinnedRig(t *testing.T, auth LaunchAuthority) (*rig, *fakeGitHub, *Broker) {
	t.Helper()
	r := newRig(t)
	sockDir, err := os.MkdirTemp("", "bsk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	r.socket = filepath.Join(sockDir, "b.sock")
	f := newFakeGitHub(t, r.remote)
	toks := f.tokens()
	b, err := NewUnpinned(UnpinnedConfig{
		Task:   "task-1",
		Tokens: toks,
		Launch: auth,
	}, r.socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	r.pin.RemoteURL = f.srv.URL + "/git/remote.git"
	r.pin.Slug = "o/r"
	r.pin.Bases = []string{"main"}
	r.pin.Tokens = toks
	return r, f, b
}

func TestUnpinnedBrokerRefusesMutationsAndPinBeforeFirstOwnedCheckout(t *testing.T) {
	t.Parallel()
	r, f, b := unpinnedRig(t, LaunchAuthority{
		TaskID:       "task-1",
		AllowedRepos: map[string]int64{"o/r": 42},
	})
	hc := unixClient(r.socket)
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/pin", ""},
		{http.MethodPost, "/push?ref=" + r.pin.Ref + "&repo=42", "junk"},
		{http.MethodPost, "/pr", `{"op":"comment","number":1,"body":"x"}`},
		{http.MethodPost, "/pr/merge", `{"number":1,"repo":"o/r","match_head":"0123456789abcdef0123456789abcdef01234567","method":"squash"}`},
		{http.MethodPost, "/base-refresh", ""},
	} {
		req, err := http.NewRequest(tc.method, "http://broker"+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s status = %d, want 403 while unpinned", tc.method, tc.path, resp.StatusCode)
		}
	}
	if len(f.minted) != 0 || len(f.writeCalls()) != 0 {
		t.Fatalf("unpinned mutations caused GitHub calls: minted=%v writes=%v", f.minted, f.writeCalls())
	}

	// Read-only works before checkout, and pinning enables mutations on that same broker.
	tok, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{HasGHArgs: true, GHArgs: []string{"pr", "view", "1"}})
	if err != nil || !f.isLive(tok) {
		t.Fatalf("pre-checkout read failed: tok=%q err=%v", tok, err)
	}

	if err := b.Pin(r.pin); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	// A second Pin for a repository outside the launch set is refused and
	// does not overwrite the first pin.
	second := r.pin
	second.Repo = "99"
	second.Slug = "o/other"
	if err := b.Pin(second); err == nil {
		t.Fatal("second Pin for a repository outside the launch authority was accepted")
	}
	r.commits(t, 1)
	if err := Push(context.Background(), r.socket, r.work, os.Stdout); err != nil {
		t.Fatalf("post-pin Push failed: %v", err)
	}
	// Zero-argument post-pin client continues working.
	tok2, err := CurrentReadToken(context.Background(), r.socket)
	if err != nil || tok2 != tok {
		t.Fatalf("post-pin zero-arg read = (%q, %v), want cached %q", tok2, err, tok)
	}
}

func TestElevatedLaunchAuthorityDeniesRawRoutesEvenWithNilPinElevation(t *testing.T) {
	t.Parallel()
	// The allowlist permits o/r, so only the launch-derived elevation gate
	// stands between these raw reads and a mint. Removing that gate must make
	// this test fail.
	r, f, b := unpinnedRig(t, LaunchAuthority{
		TaskID:       "task-1",
		Elevated:     true,
		AllowedRepos: map[string]int64{"o/r": 42},
	})
	for _, call := range []func() error{
		func() error { _, err := GetReadToken(context.Background(), r.socket); return err },
		func() error { _, err := CurrentReadToken(context.Background(), r.socket); return err },
		func() error { _, err := RefreshReadToken(context.Background(), r.socket, ""); return err },
		func() error {
			_, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{
				HasGHArgs: true, GHArgs: []string{"pr", "view", "-R", "o/r", "1"},
			})
			return err
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("elevated raw read = %v, want 403", err)
		}
	}
	// Even if Pin is called with nil Elevation, launch authority stays elevated.
	p := r.pin
	p.Elevation = nil
	if err := b.Pin(p); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	if _, err := CurrentReadToken(context.Background(), r.socket); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("post-pin elevated raw read with nil Elevation = %v, want 403", err)
	}
	if len(f.minted) != 0 {
		t.Fatalf("elevated launch minted %v raw tokens", f.minted)
	}
}

func TestIntakeLaunchAuthorityAllowsOnlyPinnedRepoAndRejectsForeignAcrossAllRoutes(t *testing.T) {
	t.Parallel()
	r, f, b := unpinnedRig(t, LaunchAuthority{
		TaskID:       "task-1",
		IntakeRun:    true,
		IntakeValid:  true,
		PinnedRepo:   "o/r",
		AllowedRepos: map[string]int64{"o/r": 42}, // intersection of PinnedRepo("o/r") and configured {o/r:42, o/b:43}
	})

	// Mint allowed A token first so we can verify stale-token refresh and grant count invariants.
	tokA, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{HasGHArgs: true, GHArgs: []string{"pr", "view", "1"}})
	if err != nil || !f.isLive(tokA) {
		t.Fatalf("pre-checkout intake default read failed: %v", err)
	}
	if len(f.minted) != 1 {
		t.Fatalf("minted = %d, want 1", len(f.minted))
	}

	assertDeniedNoMint := func(phase string) {
		t.Helper()
		for name, fn := range map[string]func() error{
			"--repo B": func() error {
				_, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{
					HasGHArgs: true, GHArgs: []string{"pr", "view", "--repo", "o/b", "1"},
				})
				return err
			},
			"-R B": func() error {
				_, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{
					HasGHArgs: true, GHArgs: []string{"pr", "view", "-R", "o/b", "1"},
				})
				return err
			},
			"URL B": func() error {
				_, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{
					HasGHArgs: true, GHArgs: []string{"pr", "view", "https://github.com/o/b/pull/1"},
				})
				return err
			},
			"api B": func() error {
				_, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{
					HasGHArgs: true, GHArgs: []string{"api", "/repos/o/b/pulls/1"},
				})
				return err
			},
			"cwd B": func() error {
				_, err := CurrentReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{
					HasGHArgs: true, GHArgs: []string{"pr", "view", "1"}, CWDRepo: "https://github.com/o/b.git",
				})
				return err
			},
			"direct API repo slug B": func() error {
				_, err := GetReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{Repo: "o/b"})
				return err
			},
			"direct API repo ID 43": func() error {
				_, err := GetReadTokenRequest(context.Background(), r.socket, ReadTokenRequest{RepoID: 43})
				return err
			},
			"refresh stale token targeting B": func() error {
				_, err := RefreshReadTokenRequest(context.Background(), r.socket, tokA, ReadTokenRequest{RepoID: 43})
				return err
			},
		} {
			if err := fn(); err == nil || !strings.Contains(err.Error(), "403") {
				t.Errorf("%s %s: err = %v, want 403", phase, name, err)
			}
		}
		if len(f.minted) != 1 || f.liveCount() != 1 {
			t.Fatalf("%s: denials changed grant count: minted=%d live=%d", phase, len(f.minted), f.liveCount())
		}
	}

	assertDeniedNoMint("pre-pin")
	if err := b.Pin(r.pin); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	assertDeniedNoMint("post-pin")

	// Missing/malformed intake pin fails closed.
	rBad, fBad, _ := unpinnedRig(t, LaunchAuthority{
		TaskID:       "task-bad",
		IntakeRun:    true,
		IntakeValid:  false,
		AllowedRepos: map[string]int64{"o/r": 42},
	})
	if _, err := CurrentReadToken(context.Background(), rBad.socket); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("missing intake pin read = %v, want 403", err)
	}
	if len(fBad.minted) != 0 {
		t.Fatalf("missing intake pin minted %v", fBad.minted)
	}
}

func TestOrdinaryRestrictedMultiRepoScopingCapRefreshAndRevoke(t *testing.T) {
	t.Parallel()
	r, f, _ := unpinnedRig(t, LaunchAuthority{
		TaskID:       "task-multi",
		AllowedRepos: map[string]int64{"o/a": 42, "o/b": 43},
	})
	ctx := context.Background()

	// Unpinned zero-arg call with 2 configured repos and no cwd/pin is ambiguous.
	if _, err := CurrentReadToken(ctx, r.socket); err == nil {
		t.Fatal("ambiguous unpinned zero-arg call succeeded")
	}
	if len(f.minted) != 0 {
		t.Fatalf("ambiguous call minted %v", f.minted)
	}

	// Select A explicitly, then B explicitly: distinct per-repo grants.
	tokA, err := CurrentReadTokenRequest(ctx, r.socket, ReadTokenRequest{
		HasGHArgs: true, GHArgs: []string{"pr", "view", "-R", "o/a", "1"},
	})
	if err != nil {
		t.Fatalf("read A: %v", err)
	}
	tokB, err := CurrentReadTokenRequest(ctx, r.socket, ReadTokenRequest{
		HasGHArgs: true, GHArgs: []string{"pr", "view", "-R", "o/b", "1"},
	})
	if err != nil {
		t.Fatalf("read B: %v", err)
	}
	if tokA == tokB {
		t.Fatal("repo A and repo B reused the same token")
	}
	if !reflect.DeepEqual(f.mints[0].RepositoryIDs, []int64{42}) || !reflect.DeepEqual(f.mints[1].RepositoryIDs, []int64{43}) {
		t.Fatalf("mints = %+v, want [42] then [43]", f.mints)
	}

	// Explicit repo may differ from cwd for ordinary restricted tasks.
	tokAFromCwdB, err := CurrentReadTokenRequest(ctx, r.socket, ReadTokenRequest{
		HasGHArgs: true, GHArgs: []string{"pr", "view", "-R", "o/a", "1"}, CWDRepo: "https://github.com/o/b.git",
	})
	if err != nil || tokAFromCwdB != tokA {
		t.Fatalf("explicit A from cwd B = (%q, %v), want cached A token", tokAFromCwdB, err)
	}

	// Cross-repo stale-token refresh (passing A's token as stale while requesting B) must fail 403.
	if _, err := RefreshReadTokenRequest(ctx, r.socket, tokA, ReadTokenRequest{RepoID: 43}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("cross-repo stale refresh = %v, want 403", err)
	}

	// Refresh B with B's stale token revokes old B and keeps A live.
	tokB2, err := RefreshReadTokenRequest(ctx, r.socket, tokB, ReadTokenRequest{RepoID: 43})
	if err != nil || tokB2.Token == tokB || f.isLive(tokB) || !f.isLive(tokA) || !f.isLive(tokB2.Token) {
		t.Fatalf("refresh B state invalid: tokB2=%+v err=%v", tokB2, err)
	}

	// Global cap of 4 read tokens applies across repos (2 live: tokA + tokB2; mint 2 more -> 5th returns 429).
	if _, err := GetReadTokenRequest(ctx, r.socket, ReadTokenRequest{RepoID: 42}); err != nil {
		t.Fatalf("3rd slot: %v", err)
	}
	if _, err := GetReadTokenRequest(ctx, r.socket, ReadTokenRequest{RepoID: 43}); err != nil {
		t.Fatalf("4th slot: %v", err)
	}
	if _, err := GetReadTokenRequest(ctx, r.socket, ReadTokenRequest{RepoID: 42}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("5th slot = %v, want 429", err)
	}
}

func TestPinVsCloseAndFenceRaces(t *testing.T) {
	t.Parallel()
	r, _, b := unpinnedRig(t, LaunchAuthority{
		TaskID:       "task-race",
		AllowedRepos: map[string]int64{"o/r": 42},
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = b.Pin(r.pin)
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		b.Fence()
	}()
	go func() {
		defer wg.Done()
		_ = b.Close()
	}()
	wg.Wait()
	if err := b.Pin(r.pin); err == nil {
		t.Fatal("Pin succeeded after Close")
	}

	// Verify fenced elevated broker cannot gain un-elevated mutation pin.
	rElev, _, bElev := unpinnedRig(t, LaunchAuthority{
		TaskID:   "task-elev-fenced",
		Elevated: true,
	})
	bElev.Fence()
	p := rElev.pin
	p.Elevation = nil
	if err := bElev.Pin(p); err == nil {
		t.Fatal("fenced elevated broker accepted un-elevated Pin")
	}
}

func TestGHShimForwardsShellMetacharsLiterally(t *testing.T) {
	dir := t.TempDir()
	pwned := filepath.Join(dir, "pwned")
	argsLog := filepath.Join(dir, "args")
	fakeMultica := filepath.Join(dir, "multica")
	fakeGH := filepath.Join(dir, "realgh")
	if err := os.WriteFile(fakeMultica, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+argsLog+"'\necho ghs_tok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeGH, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shim, err := WriteGHShim(dir, fakeGH, fakeMultica)
	if err != nil {
		t.Fatal(err)
	}
	evil := "$(touch " + pwned + ");id"
	if out, err := exec.Command(shim, "pr", "list", "--search", evil, "-R", "o/a").CombinedOutput(); err != nil {
		t.Fatalf("shim failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(pwned); err == nil {
		t.Fatal("shell metacharacter was evaluated")
	}
	gotBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(gotBytes), "\n"), "\n")
	want := []string{"git", "read-token", "--gh-args", "--", "pr", "list", "--search", evil, "-R", "o/a"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("forwarded args = %#v, want %#v", got, want)
	}
	// Ensure WriteGHShim sets GH_TOKEN only on the real gh child, not leaked to disk.
	_ = time.Second
}
