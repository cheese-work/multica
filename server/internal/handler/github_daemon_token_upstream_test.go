package handler

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cibroker/mint"
)

// A refused mint carries GitHub's status, reason, message and the time a
// rate limit lifts in a structured object, so the daemon need not parse the
// sentence.
func TestDaemonMintErrorUpstreamDetail(t *testing.T) {
	reset := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
	err := classifyDaemonMintError(&mint.UpstreamError{
		Op: "mint", Status: 403, Reason: "rate_limit", Message: "API rate limit exceeded", Reset: reset,
	})
	raw, merr := json.Marshal(err.upstreamDetail())
	if merr != nil {
		t.Fatal(merr)
	}
	const want = `{"message":"API rate limit exceeded","reason":"rate_limit","reset":"2026-12-10T20:00:00Z","status":403}`
	if string(raw) != want {
		t.Fatalf("upstream detail = %s, want %s", raw, want)
	}
	// Wrapped by a later stage, the details still travel.
	wrapped := classifyDaemonMintError(wrapDaemonMintErr(mintStageMint, errors.Join(&mint.UpstreamError{Op: "mint", Status: 403, Message: "Resource not accessible by integration"})))
	if wrapped.upstreamMsg != "Resource not accessible by integration" || wrapped.upstreamStatus != 403 {
		t.Fatalf("wrapped detail = %+v", wrapped)
	}
}
