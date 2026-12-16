package broker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseRateLimit(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	hdr := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	reset := now.Add(20 * time.Minute)
	cases := []struct {
		name   string
		status int
		h      http.Header
		body   string
		ok     bool
		want   time.Time
	}{
		{"primary 403 uses X-RateLimit-Reset", 403, hdr("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10)), `{"message":"API rate limit exceeded"}`, true, reset},
		{"429 uses Retry-After", 429, hdr("Retry-After", "90"), ``, true, now.Add(90 * time.Second)},
		{"Retry-After beats reset header", 403, hdr("Retry-After", "30", "X-RateLimit-Remaining", "0", "X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10)), ``, true, now.Add(30 * time.Second)},
		{"secondary limit without headers falls back", 403, hdr(), `{"message":"You have exceeded a secondary rate limit."}`, true, now.Add(DefaultRateLimitWait)},
		{"bare 429 falls back", 429, hdr(), ``, true, now.Add(DefaultRateLimitWait)},
		{"reset in the past means now", 403, hdr("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)), ``, true, now},
		{"reset beyond the cap is capped", 403, hdr("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", strconv.FormatInt(now.Add(10*time.Hour).Unix(), 10)), ``, true, now.Add(MaxRateLimitWait)},
		{"Retry-After HTTP date", 429, hdr("Retry-After", now.Add(45*time.Second).Format(http.TimeFormat)), ``, true, now.Add(45 * time.Second)},
		{"permission 403 is not a rate limit", 403, hdr("X-RateLimit-Remaining", "4000"), `{"message":"Resource not accessible by integration"}`, false, time.Time{}},
		{"404 is not a rate limit", 404, hdr("X-RateLimit-Remaining", "0"), ``, false, time.Time{}},
		{"500 is not a rate limit", 500, hdr(), `rate limit`, false, time.Time{}},
	}
	for _, c := range cases {
		got, ok := ParseRateLimit(c.status, c.h, []byte(c.body), now)
		if ok != c.ok {
			t.Fatalf("%s: ok=%v, want %v", c.name, ok, c.ok)
		}
		if ok && !got.ResetAt.Equal(c.want) {
			t.Fatalf("%s: reset %s, want %s", c.name, got.ResetAt, c.want)
		}
	}
}

func TestRateLimitedErrorText(t *testing.T) {
	t.Parallel()
	e := &RateLimitedError{ResetAt: time.Date(2026, 12, 10, 10, 30, 0, 0, time.UTC)}
	got := e.Error()
	if !strings.HasPrefix(got, ReasonGitHubRateLimited) || !strings.Contains(got, "2026-12-10T10:30:00Z") {
		t.Fatalf("error %q", got)
	}
	parsed, ok := ParseRateLimitedMessage("pr create refused (429): " + got)
	if !ok || !parsed.ResetAt.Equal(e.ResetAt) {
		t.Fatalf("round trip: %+v %v", parsed, ok)
	}
	if _, ok := ParseRateLimitedMessage("push refused (403): nope"); ok {
		t.Fatal("plain refusal parsed as rate limit")
	}
}

// A GitHub rate limit on a PR write comes back to the run as a typed 429 with
// the reset time, and the write is reported as not applied.
func TestPRRateLimitedIsTyped(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	reset := time.Now().Add(15 * time.Minute).Truncate(time.Second)
	f.limit = &fakeLimit{reset: reset}
	title := "T"
	_, err := PR(context.Background(), r.socket, PRRequest{Op: "create", Title: &title, Base: "main"})
	var rl *RateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("err %v, want RateLimitedError", err)
	}
	if !rl.ResetAt.Equal(reset) {
		t.Fatalf("reset %s, want %s", rl.ResetAt, reset)
	}
	if len(f.prs) != 0 {
		t.Fatalf("a rate-limited create left PRs %v", f.prs)
	}
	if f.liveCount() != 0 {
		t.Fatal("token not revoked after a rate-limited call")
	}
}

// A refusal that is not a rate limit stays an ordinary refusal.
func TestPRForbiddenIsNotRateLimited(t *testing.T) {
	t.Parallel()
	r, f, _ := tokenRig(t, nil)
	f.limit = &fakeLimit{notALimit: true}
	title := "T"
	_, err := PR(context.Background(), r.socket, PRRequest{Op: "create", Title: &title, Base: "main"})
	var rl *RateLimitedError
	if err == nil || errors.As(err, &rl) {
		t.Fatalf("err %v, want a plain refusal", err)
	}
}

func TestRateLimitedFromGit(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	rl, ok := rateLimitedFromGit("remote: API rate limit exceeded for installation.\nfatal: unable to access", now)
	if !ok || !rl.ResetAt.Equal(now.Add(DefaultRateLimitWait)) {
		t.Fatalf("got %+v %v", rl, ok)
	}
	if _, ok := rateLimitedFromGit("! [rejected] x -> x (non-fast-forward)", now); ok {
		t.Fatal("a non-fast-forward rejection is not a rate limit")
	}
}

// A remote that answers every request with one status, so the preflight git
// calls (default branch lookup, default branch fetch) fail the way GitHub does.
func statusRemote(t *testing.T, status int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "refused", status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/repo.git"
}

// A rate limit during the push's own preflight reaches the client as a typed
// error with a reset time, and nothing reaches the remote. An ordinary
// refusal at the same step stays untyped.
func TestPushPreflightRateLimitIsTyped(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		status  int
		limited bool
	}{
		{"limited", http.StatusTooManyRequests, true},
		{"plain", http.StatusInternalServerError, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.write(t, "src/a.go", "package a // limited\n")
			real := r.pin.RemoteURL
			r.pin.RemoteURL = statusRemote(t, c.status)
			r.start(t)
			before := time.Now()
			err := Push(context.Background(), r.socket, r.work, io.Discard)
			var rl *RateLimitedError
			if got := errors.As(err, &rl); got != c.limited {
				t.Fatalf("typed = %v, want %v (err %v)", got, c.limited, err)
			}
			if c.limited && !rl.ResetAt.After(before) {
				t.Fatalf("reset_at %v is not after %v", rl.ResetAt, before)
			}
			if err == nil {
				t.Fatal("push succeeded against a refusing remote")
			}
			if got := git(t, real, "rev-parse", "--verify", "--quiet", "refs/heads/main"); got != r.base {
				t.Fatalf("main moved to %q", got)
			}
			if r.remoteRef(t, r.pin.Ref) != "" {
				t.Fatal("the task branch reached the remote")
			}
		})
	}
}

// The protected-path check fetches the default branch; a rate limit there is
// typed and marks the push as not applied.
func TestCheckProtectedFetchRateLimitIsTyped(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.pin.RemoteURL = statusRemote(t, http.StatusTooManyRequests)
	b := r.start(t)
	work := filepath.Join(t.TempDir(), "work.git")
	git(t, filepath.Dir(work), "init", "--bare", work)
	b.activate(r.pin) // a push does this under b.mu before any check
	status, err := b.checkProtected(context.Background(), work, "refs/heads/main", r.base, nil, nil, nil)
	var rl *RateLimitedError
	if !errors.As(err, &rl) || status != http.StatusTooManyRequests {
		t.Fatalf("status %d err %v, want 429 and a typed rate limit", status, err)
	}
	if !errors.As(err, new(notApplied)) {
		t.Fatalf("err %v is not marked not applied", err)
	}
}

// A rate limit at the final push (after preflight passed and the operation was
// authorized) reaches the client as a typed error with a reset time, and the
// push is marked not applied: the remote is untouched.
func TestFinalPushRateLimitIsTyped(t *testing.T) {
	t.Parallel()
	r, _, _ := tokenRig(t, nil)
	hook := filepath.Join(r.remote, "hooks", "pre-receive")
	script := "#!/bin/sh\necho 'remote: API rate limit exceeded for installation.' >&2\nexit 1\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.commits(t, 1)
	before := time.Now()
	err := Push(context.Background(), r.socket, r.work, io.Discard)
	var rl *RateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("err %v, want a typed rate limit", err)
	}
	if !rl.ResetAt.After(before) {
		t.Fatalf("reset_at %v is not after %v", rl.ResetAt, before)
	}
	if got := git(t, r.remote, "rev-parse", "--verify", "--quiet", "refs/heads/main"); got != r.base {
		t.Fatalf("main moved to %q", got)
	}
	if r.remoteRef(t, r.pin.Ref) != "" {
		t.Fatal("the task branch reached the remote")
	}
}

// A rate-limited refusal tells the daemon's hook the reset time (CHE-12263); an
// ordinary refusal does not.
func TestRateLimitedRefusalTellsTheHook(t *testing.T) {
	t.Parallel()
	got := make(chan time.Time, 4)
	r, _, _ := tokenRig(t, func(p *Pin) { p.OnRateLimited = func(at time.Time) { got <- at } })
	hook := filepath.Join(r.remote, "hooks", "pre-receive")
	script := "#!/bin/sh\necho 'remote: API rate limit exceeded for installation.' >&2\nexit 1\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.commits(t, 1)
	before := time.Now()
	err := Push(context.Background(), r.socket, r.work, io.Discard)
	var rl *RateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("err %v, want a typed rate limit", err)
	}
	select {
	case at := <-got:
		if !at.Truncate(time.Second).Equal(rl.ResetAt) || !at.After(before) { // the wire carries whole seconds
			t.Fatalf("hook got %v, client got %v (before %v)", at, rl.ResetAt, before)
		}
	default:
		t.Fatal("the rate-limit hook was not called")
	}
}

func TestPlainRefusalDoesNotCallTheHook(t *testing.T) {
	t.Parallel()
	called := make(chan time.Time, 1)
	r, f, _ := tokenRig(t, func(p *Pin) { p.OnRateLimited = func(at time.Time) { called <- at } })
	f.limit = &fakeLimit{notALimit: true}
	title := "T"
	if _, err := PR(context.Background(), r.socket, PRRequest{Op: "create", Title: &title, Base: "main"}); err == nil {
		t.Fatal("PR succeeded against a refusing GitHub")
	}
	select {
	case at := <-called:
		t.Fatalf("hook called with %v for a permission refusal", at)
	default:
	}
}
