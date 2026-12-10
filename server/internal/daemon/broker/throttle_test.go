package broker

import (
	"context"
	"errors"
	"testing"
	"time"
)

// throttledSource is a token source whose server refuses every mint because
// the shared GitHub quota is below the write-headroom floor.
type throttledSource struct{ wait time.Duration }

func (s throttledSource) Mint(context.Context, int64, map[string]string) (string, time.Time, GitIdentity, error) {
	return "", time.Time{}, GitIdentity{}, &ThrottledError{RetryAfter: s.wait, Message: "GitHub App quota is below the write-headroom floor"}
}

// The full path: server refusal -> token source -> broker mint -> broker HTTP
// answer -> the client the gh read shim uses. The shim must see 429 and the
// advertised wait, not a generic 502.
func TestReadTokenThrottleReachesTheShimClient(t *testing.T) {
	t.Parallel()
	r, f, _ := readRig(t, func(p *Pin) {
		tokens := p.Tokens
		tokens.Source = throttledSource{wait: 90 * time.Second}
	})
	f.addPR("agent/x/task-1", 42)

	_, err := GetReadToken(context.Background(), r.socket)
	var throttled *ThrottledError
	if !errors.As(err, &throttled) {
		t.Fatalf("err = %v, want a *ThrottledError", err)
	}
	if throttled.RetryAfter != 90*time.Second {
		t.Fatalf("RetryAfter = %v, want 90s", throttled.RetryAfter)
	}
	if len(f.minted) != 0 {
		t.Fatalf("minted %v, want no GitHub token for a throttled read", f.minted)
	}
}
