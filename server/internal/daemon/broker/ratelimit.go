package broker

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// ReasonGitHubRateLimited is the typed reason a GitHub 403/429 rate limit
	// carries from the broker to the run and to the server.
	ReasonGitHubRateLimited = "github_rate_limited"
	// DefaultRateLimitWait is the wait for a limit that names no reset time
	// (a secondary limit without headers): GitHub asks for at least a minute.
	DefaultRateLimitWait = 60 * time.Second
	// MaxRateLimitWait bounds any reset time, so a bad header never parks a run
	// for more than a little over the primary limit's one-hour window.
	MaxRateLimitWait = 70 * time.Minute

	// Headers the broker sets on a rate-limited answer.
	HeaderErrorKind = "X-Multica-Error"
	HeaderResetAt   = "X-Multica-Reset-At"
)

// RateLimitedError says GitHub refused a call because of a rate limit and when
// it may be retried. It proves the call was not applied.
type RateLimitedError struct {
	ResetAt time.Time
}

func (e *RateLimitedError) Error() string {
	return ReasonGitHubRateLimited + ": GitHub rate limit reached; reset_at=" +
		e.ResetAt.UTC().Format(time.RFC3339) + "; retry after that time"
}

var resetAtRE = regexp.MustCompile(ReasonGitHubRateLimited + `:.*reset_at=(\S+?);`)

// ParseRateLimitedMessage reads a RateLimitedError back from an error message
// a client received, so the CLI can type an error it only holds as text.
func ParseRateLimitedMessage(msg string) (*RateLimitedError, bool) {
	m := resetAtRE.FindStringSubmatch(msg)
	if m == nil {
		return nil, false
	}
	at, err := time.Parse(time.RFC3339, m[1])
	if err != nil {
		return nil, false
	}
	return &RateLimitedError{ResetAt: at}, true
}

// ParseRateLimit decides whether a GitHub answer is a rate limit and when the
// call may be retried. A 429 always is. A 403 is when GitHub says the budget is
// spent (X-RateLimit-Remaining: 0), asks for a wait (Retry-After) or names a
// rate limit in its message; any other 403 is a permission refusal.
// Retry-After wins over X-RateLimit-Reset. The reset is never in the past and
// never more than MaxRateLimitWait away.
func ParseRateLimit(status int, h http.Header, body []byte, now time.Time) (*RateLimitedError, bool) {
	if status != http.StatusTooManyRequests && status != http.StatusForbidden {
		return nil, false
	}
	retryAfter, hasRetryAfter := parseRetryAfter(h.Get("Retry-After"), now)
	reset, hasReset := time.Time{}, false
	if n, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && n > 0 {
		reset, hasReset = time.Unix(n, 0), true
	}
	spent := strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0"
	named := strings.Contains(strings.ToLower(string(body)), "rate limit")
	if status == http.StatusForbidden && !spent && !hasRetryAfter && !named {
		return nil, false
	}
	at := now.Add(DefaultRateLimitWait)
	switch {
	case hasRetryAfter:
		at = retryAfter
	case hasReset && (spent || status == http.StatusTooManyRequests || named):
		at = reset
	}
	if at.Before(now) {
		at = now
	}
	if limit := now.Add(MaxRateLimitWait); at.After(limit) {
		at = limit
	}
	return &RateLimitedError{ResetAt: at}, true
}

func parseRetryAfter(v string, now time.Time) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil && secs >= 0 {
		return now.Add(time.Duration(secs) * time.Second), true
	}
	if at, err := http.ParseTime(v); err == nil {
		return at, true
	}
	return time.Time{}, false
}

// rateLimitedFromGit reads a failed git push. git prints no headers, so the
// reset is the default wait.
func rateLimitedFromGit(out string, now time.Time) (*RateLimitedError, bool) {
	l := strings.ToLower(out)
	if strings.Contains(l, "rate limit") || strings.Contains(l, "error: 429") {
		return &RateLimitedError{ResetAt: now.Add(DefaultRateLimitWait)}, true
	}
	return nil, false
}

// writeRefusal answers a failed request. A rate limit carries its typed headers
// so the client can tell it from any other refusal. onRateLimited, when set,
// is told the reset time so the server can wake the issue then (CHE-12263).
func writeRefusal(w http.ResponseWriter, err error, status int, onRateLimited func(time.Time)) {
	if rl, ok := asRateLimited(err); ok {
		if onRateLimited != nil {
			onRateLimited(rl.ResetAt)
		}
		w.Header().Set(HeaderErrorKind, ReasonGitHubRateLimited)
		w.Header().Set(HeaderResetAt, rl.ResetAt.UTC().Format(time.RFC3339))
		status = http.StatusTooManyRequests
	}
	http.Error(w, err.Error(), status)
}

func asRateLimited(err error) (*RateLimitedError, bool) {
	var rl *RateLimitedError
	if errors.As(err, &rl) {
		return rl, true
	}
	return nil, false
}

// rateLimitedResponse types a refusal a client read, from the headers the
// broker set.
func rateLimitedResponse(resp *http.Response) (*RateLimitedError, bool) {
	if resp.Header.Get(HeaderErrorKind) != ReasonGitHubRateLimited {
		return nil, false
	}
	at, err := time.Parse(time.RFC3339, resp.Header.Get(HeaderResetAt))
	if err != nil {
		return nil, false
	}
	return &RateLimitedError{ResetAt: at}, true
}
