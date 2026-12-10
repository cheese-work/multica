package handler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
)

type fakeTokenAdmitter struct {
	err   error
	write []bool
}

func (f *fakeTokenAdmitter) AdmitBrokerToken(_ context.Context, _ int64, write bool) error {
	f.write = append(f.write, write)
	return f.err
}

func TestDaemonGitHubTokenIsWrite(t *testing.T) {
	read := map[string]string{"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read", "metadata": "read"}
	push := map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}
	if daemonGitHubTokenIsWrite(read) {
		t.Fatal("the read-only set must not count as a write token")
	}
	if !daemonGitHubTokenIsWrite(push) {
		t.Fatal("the push set must count as a write token")
	}
}

func TestAdmitDaemonGitHubTokenShedsOnlyOnAShedAnswer(t *testing.T) {
	read := map[string]string{"contents": "read"}
	push := map[string]string{"contents": "write"}
	shed := &ghsnapshot.RateLimitError{RetryAfter: 90 * time.Second, Shed: true}

	f := &fakeTokenAdmitter{err: shed}
	if wait, refused := admitDaemonGitHubToken(context.Background(), f, 1, read); !refused || wait != 90*time.Second {
		t.Fatalf("read token: wait=%v refused=%v, want a 90s refusal", wait, refused)
	}
	if len(f.write) != 1 || f.write[0] {
		t.Fatalf("read request must reach the gate as a read, got %v", f.write)
	}
	// The gate is told a push is a write, so it never sheds it.
	f = &fakeTokenAdmitter{}
	if _, refused := admitDaemonGitHubToken(context.Background(), f, 1, push); refused || len(f.write) != 1 || !f.write[0] {
		t.Fatalf("push token: refused=%v writes=%v, want admitted as a write", refused, f.write)
	}
	// A failure that is not a shed never blocks a run.
	if _, refused := admitDaemonGitHubToken(context.Background(), &fakeTokenAdmitter{err: errors.New("boom")}, 1, read); refused {
		t.Fatal("a non-shed error must admit the token")
	}
	if _, refused := admitDaemonGitHubToken(context.Background(), nil, 1, read); refused {
		t.Fatal("no gate configured must admit the token")
	}
}
