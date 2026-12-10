package broker

import (
	"context"
	"errors"
	"net/http"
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
