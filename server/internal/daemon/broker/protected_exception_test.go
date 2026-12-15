package broker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// CHE-13084: a scoped, one-time exception lets one exact branch and commit
// change named protected paths. The workspace policy itself never changes.

func (r *rig) headSHA(t testing.TB) string {
	t.Helper()
	return git(t, r.work, "rev-parse", r.pin.Ref)
}

func (r *rig) except(t testing.TB, ex func(sha string) []Exception) {
	t.Helper()
	sha := r.headSHA(t)
	r.pin.Exceptions = func(context.Context) ([]Exception, error) { return ex(sha), nil }
}

func (r *rig) pushStatus(t testing.TB) (int, string) {
	t.Helper()
	return r.post(t, r.pushQuery(), bytes.NewReader(r.bundleOf(t)))
}

func TestPushAllowsProtectedPathUnderExactException(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, "AGENTS.md", "reviewed change\n")
	r.except(t, func(sha string) []Exception {
		return []Exception{{ID: "g1", Repo: r.pin.Repo, Ref: r.pin.Ref, SHA: sha, Paths: []string{"AGENTS.md"}, ExpiresAt: time.Now().Add(time.Hour)}}
	})
	r.start(t)
	if code, body := r.pushStatus(t); code != 200 {
		t.Fatalf("status %d (%s), want 200", code, body)
	}
	if got := r.remoteRef(t, r.pin.Ref); got != r.headSHA(t) {
		t.Fatalf("remote branch at %q, want the pushed commit", got)
	}
}

func TestPushRefusesProtectedPathOutsideTheException(t *testing.T) {
	t.Parallel()
	valid := func(r *rig, sha string) Exception {
		return Exception{ID: "g1", Repo: r.pin.Repo, Ref: r.pin.Ref, SHA: sha, Paths: []string{"AGENTS.md"}, ExpiresAt: time.Now().Add(time.Hour)}
	}
	for name, tc := range map[string]struct {
		edit func(*rig, testing.TB)
		ex   func(r *rig, sha string) []Exception
	}{
		"branch": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.Ref = "refs/heads/agent/x/other"
				return []Exception{e}
			},
		},
		"sha": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.SHA = strings.Repeat("a", 40)
				return []Exception{e}
			},
		},
		"expired": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.ExpiresAt = time.Now().Add(-time.Second)
				return []Exception{e}
			},
		},
		"no expiry": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.ExpiresAt = time.Time{}
				return []Exception{e}
			},
		},
		"revoked": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex:   func(r *rig, sha string) []Exception { return nil },
		},
		"other path": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n"); r.write(t, ".github/ci.yml", "y\n") },
			ex:   func(r *rig, sha string) []Exception { return []Exception{valid(r, sha)} },
		},
		"nested": {
			edit: func(r *rig, t testing.TB) { r.write(t, "a/AGENTS.md", "x\n") },
			ex:   func(r *rig, sha string) []Exception { return []Exception{valid(r, sha)} },
		},
		"other repository": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.Repo = "43"
				return []Exception{e}
			},
		},
		"no repository": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.Repo = ""
				return []Exception{e}
			},
		},
		"malformed pattern": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.Paths = []string{"[", "AGENTS.[md", "**/[x"}
				return []Exception{e}
			},
		},
		"no paths": {
			edit: func(r *rig, t testing.TB) { r.write(t, "AGENTS.md", "x\n") },
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.Paths = nil
				return []Exception{e}
			},
		},
		"symlink": {
			edit: func(r *rig, t testing.TB) {
				if err := os.MkdirAll(filepath.Join(r.work, "src"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../AGENTS.md", filepath.Join(r.work, "src", "link.md")); err != nil {
					t.Fatal(err)
				}
				git(t, r.work, "add", "-A")
				git(t, r.work, "commit", "-m", "link")
			},
			ex: func(r *rig, sha string) []Exception {
				e := valid(r, sha)
				e.Paths = []string{"src/**"}
				return []Exception{e}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tc.edit(r, t)
			r.except(t, func(sha string) []Exception { return tc.ex(r, sha) })
			r.start(t)
			code, body := r.pushStatus(t)
			if code != 403 {
				t.Fatalf("status %d (%s), want 403", code, body)
			}
			if got := r.remoteRef(t, r.pin.Ref); got != "" {
				t.Fatalf("remote gained %s at %s", r.pin.Ref, got)
			}
		})
	}
}

func TestPushRefusesProtectedPathWhenExceptionLookupFails(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, "AGENTS.md", "x\n")
	r.pin.Exceptions = func(context.Context) ([]Exception, error) { return nil, errors.New("server down") }
	r.start(t)
	if code, body := r.pushStatus(t); code != 403 {
		t.Fatalf("status %d (%s), want 403", code, body)
	}
}

// An ordinary push never needs the exception source, so an outage there does
// not block it.
func TestPushWithoutProtectedChangeIgnoresExceptionOutage(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, "src/a.go", "package a // changed\n")
	r.pin.Exceptions = func(context.Context) ([]Exception, error) { return nil, errors.New("server down") }
	r.start(t)
	if code, body := r.pushStatus(t); code != 200 {
		t.Fatalf("status %d (%s), want 200", code, body)
	}
}

// The exception is read on every push: a second commit is never covered by the
// first commit's exception, and a revoke applies to the next push of the very
// commit that was granted.
func TestPushExceptionReadLiveAndBoundToOneCommit(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, "AGENTS.md", "first\n")
	first := r.headSHA(t)
	live := true
	r.pin.Exceptions = func(context.Context) ([]Exception, error) {
		if !live {
			return nil, nil
		}
		return []Exception{{ID: "g1", Repo: r.pin.Repo, Ref: r.pin.Ref, SHA: first, Paths: []string{"AGENTS.md"}, ExpiresAt: time.Now().Add(time.Hour)}}, nil
	}
	r.start(t)
	if code, body := r.pushStatus(t); code != 200 {
		t.Fatalf("first push status %d (%s), want 200", code, body)
	}
	r.write(t, "AGENTS.md", "second\n")
	if code, body := r.pushStatus(t); code != 403 {
		t.Fatalf("second commit status %d (%s), want 403", code, body)
	}
	// Back on the granted commit the exception still applies, until it is revoked.
	git(t, r.work, "reset", "--hard", "-q", first)
	if code, body := r.pushStatus(t); code != 200 {
		t.Fatalf("granted commit again: status %d (%s), want 200", code, body)
	}
	live = false
	if code, body := r.pushStatus(t); code != 403 {
		t.Fatalf("revoked, granted commit: status %d (%s), want 403", code, body)
	}
}
