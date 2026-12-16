package broker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Refusal codes. A refusal body starts with its code, so a caller (and the
// agent reading it) can tell a pin problem from a GitHub failure behind a
// token mint; both would otherwise be a bare 403.
const (
	codeUnpinned    = "broker_unpinned"       // no owned checkout has pinned this broker yet
	codeWrongRef    = "wrong_ref"             // the ref is not the pinned task branch
	codeWrongRepo   = "wrong_repo"            // the repository is not the pinned one
	codeRateLimited = "github_rate_limited"   // GitHub refused the token request over a rate limit
	codeForbidden   = "github_forbidden"      // GitHub refused the token request over permissions
	codeNotReady    = "pr_not_ready"          // the PR is CONFLICTING or a required check already failed
	codeUpstream    = "github_upstream_error" // GitHub failed the token request another way

	// workflows:write refusals. Only the first means GitHub refused the permission;
	// the others are the broker's or the server's own checks.
	codeWorkflowsPermission    = "workflows_permission_missing"  // GitHub refused a workflows:write token over permissions
	codeWorkflowsInvalid       = "workflows_push_invalid"        // the push's workflow files cannot be covered by one exception
	codeWorkflowsNotAuthorized = "workflows_push_not_authorized" // the server did not authorize this push for a workflows token
)

// refusal is an error whose text is "<code>: <message>".
type refusal struct{ code, msg string }

func (e refusal) Error() string { return e.code + ": " + e.msg }

func refuse(code, format string, a ...any) error {
	return refusal{code: code, msg: fmt.Sprintf(format, a...)}
}

func errUnpinned() error {
	return refuse(codeUnpinned, "the broker is read-only until an owned checkout pins it (run `multica repo checkout` for this task's repository)")
}

// reasonPermissions is the server's classification of a mint GitHub refused
// because the App installation lacks a requested permission.
const reasonPermissions = "permissions"

// UpstreamError is a refusal of a token request by GitHub, or by the server
// that mints on the daemon's behalf, with what the caller needs to act on it.
type UpstreamError struct {
	Status     int
	Message    string        // GitHub's own message; never holds a token
	Reason     string        // the server's classification of a refused mint: "permissions", "repository_ids", "rate_limit" or empty
	RetryAfter time.Duration // from Retry-After, zero when absent
	Reset      time.Time     // from X-RateLimit-Reset, zero when absent
	Exhausted  bool          // X-RateLimit-Remaining was 0
	Limited    bool          // the source says outright that this is a rate limit
}

func (e *UpstreamError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("status %d", e.Status)
	}
	return fmt.Sprintf("status %d: %s", e.Status, e.Message)
}

// newUpstreamError reads a failed GitHub answer. body is the raw response body.
func newUpstreamError(status int, h http.Header, body []byte) *UpstreamError {
	e := &UpstreamError{Status: status, Message: message(body)}
	if s, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	if s, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil && s > 0 {
		e.Reset = time.Unix(s, 0).UTC()
	}
	e.Exhausted = strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0"
	return e
}

// message is GitHub's "message" field, or the first 200 bytes of a body that has none.
func message(body []byte) string {
	var m struct{ Message string }
	if json.Unmarshal(body, &m) == nil && m.Message != "" {
		return truncate(m.Message)
	}
	return truncate(strings.TrimSpace(string(body)))
}

func truncate(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

// rateLimited tells a rate limit from a permission error: GitHub answers
// both 403 and 429 for a limit, and only the headers and message separate a
// limit from a missing grant.
func (e *UpstreamError) rateLimited() bool {
	return e.Limited || e.Status == http.StatusTooManyRequests ||
		(e.Status == http.StatusForbidden && (e.Exhausted || e.RetryAfter > 0 || strings.Contains(strings.ToLower(e.Message), "rate limit")))
}

// classify turns a refused token request into the HTTP status and the named
// refusal to answer the caller with.
func (e *UpstreamError) classify() (int, error) {
	switch {
	case e.rateLimited():
		return http.StatusTooManyRequests, refuse(codeRateLimited, "GitHub refused the token request over a rate limit%s: %s", e.resetText(), e.Message)
	case e.Status == http.StatusForbidden:
		return http.StatusForbidden, refuse(codeForbidden, "GitHub refused the token request (a permission, not the broker pin): %s", e.Message)
	}
	return http.StatusBadGateway, refuse(codeUpstream, "GitHub failed the token request with %s", e.Error())
}

func (e *UpstreamError) resetText() string {
	reset := e.Reset
	if reset.IsZero() && e.RetryAfter > 0 {
		reset = time.Now().Add(e.RetryAfter).UTC().Truncate(time.Second)
	}
	var parts []string
	if e.RetryAfter > 0 {
		parts = append(parts, fmt.Sprintf("retry after %ds", int(e.RetryAfter.Seconds())))
	}
	if !reset.IsZero() {
		parts = append(parts, "resets at "+reset.Format(time.RFC3339))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
