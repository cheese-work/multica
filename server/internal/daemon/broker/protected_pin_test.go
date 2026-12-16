package broker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// CHE-13227: an exception approved for commit C1 also covers a later commit on
// the same branch, for a protected path that still holds exactly the approved
// content (same blob and mode, or still deleted). Anything else stays refused.

const pinPath = ".github/release-tools/a.py"

// grant approves the current head for paths and returns that commit and the
// live exception, which a test may edit before the next push. The exception
// list stands in for the server: RecordPins stores the pins on it once, as the
// server does, and the broker reads them back on the next push.
func (r *rig) grant(t testing.TB, paths ...string) (string, *Exception) {
	t.Helper()
	c1 := r.headSHA(t)
	ex := &Exception{ID: "g1", Repo: r.pin.Repo, Ref: r.pin.Ref, SHA: c1, Paths: paths, ExpiresAt: time.Now().Add(time.Hour)}
	r.pin.Exceptions = func(context.Context) ([]Exception, error) { return []Exception{*ex}, nil }
	r.pin.RecordPins = func(_ context.Context, id, sha string, entries map[string]PathPin) error {
		if id != ex.ID || sha != ex.SHA {
			t.Errorf("RecordPins(%q, %q), want the granted exception %q at %q", id, sha, ex.ID, ex.SHA)
		}
		if ex.Pins == nil {
			ex.Pins = entries
		}
		return nil
	}
	return c1, ex
}

func (r *rig) wantPush(t testing.TB, want int, what string) {
	t.Helper()
	if code, body := r.pushStatus(t); code != want {
		t.Fatalf("%s: status %d (%s), want %d", what, code, body, want)
	}
}

func TestPinnedExceptionAllowsFollowUpThatLeavesTheApprovedPathAlone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, pinPath, "print('release')\n")
	c1, _ := r.grant(t, ".github/release-tools/**")
	r.start(t)
	r.wantPush(t, 200, "C1")
	r.write(t, "src/app.go", "package app\n")
	c2 := r.headSHA(t)
	r.wantPush(t, 200, "C2 (src only, no re-approval)")
	if got := r.remoteRef(t, r.pin.Ref); got != c2 || c2 == c1 {
		t.Fatalf("remote at %q, want C2 %q", got, c2)
	}
}

func TestPinnedExceptionRefusesAnyChangeToAPinnedOrOtherProtectedPath(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*rig, testing.TB){
		"one byte": func(r *rig, t testing.TB) { r.write(t, pinPath, "print('release!')\n") },
		"mode": func(r *rig, t testing.TB) {
			git(t, r.work, "update-index", "--chmod=+x", pinPath)
			git(t, r.work, "commit", "-m", "chmod")
		},
		"second protected":     func(r *rig, t testing.TB) { r.write(t, ".github/workflows/x.yml", "x\n") },
		"sibling not approved": func(r *rig, t testing.TB) { r.write(t, ".github/release-tools/b.py", "x\n") },
		"pinned unchanged but second protected changed": func(r *rig, t testing.TB) {
			r.write(t, "src/app.go", "package app\n")
			r.write(t, "AGENTS.md", "x\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.write(t, pinPath, "print('release')\n")
			c1, _ := r.grant(t, pinPath)
			r.start(t)
			r.wantPush(t, 200, "C1")
			edit(r, t)
			r.wantPush(t, 403, "follow-up")
			if got := r.remoteRef(t, r.pin.Ref); got != c1 {
				t.Fatalf("remote moved to %q, want it left at %q", got, c1)
			}
		})
	}
}

// The pins are the exact entries of the approved commit: mode and blob OID, or
// an explicit deletion, for the protected paths it changed and nothing else.
func TestPinnedExceptionRecordsTheApprovedEntries(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, pinPath, "print('release')\n")
	git(t, r.work, "rm", "-q", ".github/ci.yml")
	git(t, r.work, "commit", "-m", "rm ci")
	_, ex := r.grant(t, ".github/**")
	r.start(t)
	r.wantPush(t, 200, "C1")
	want := map[string]PathPin{
		pinPath:          {Mode: "100644", OID: git(t, r.work, "rev-parse", "HEAD:"+pinPath)},
		".github/ci.yml": {Deleted: true},
	}
	if len(ex.Pins) != len(want) || ex.Pins[pinPath] != want[pinPath] || ex.Pins[".github/ci.yml"] != want[".github/ci.yml"] {
		t.Fatalf("recorded pins %+v, want %+v", ex.Pins, want)
	}
}

// An approved file-to-directory replacement still pushes under the exact
// approval; the replaced path has no pin, so a later push never covers it.
func TestApprovedFileToDirectoryReplacementPushesAndStaysExactOnly(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	git(t, r.work, "rm", "-q", ".github/ci.yml")
	r.write(t, ".github/ci.yml/x.yml", "x\n")
	c1, ex := r.grant(t, ".github/**")
	r.start(t)
	r.wantPush(t, 200, "C1 (file replaced by a directory)")
	if _, ok := ex.Pins[".github/ci.yml"]; ok || ex.Pins[".github/ci.yml/x.yml"].Mode != "100644" {
		t.Fatalf("recorded pins %+v, want only the file below the directory", ex.Pins)
	}
	r.write(t, "src/app.go", "package app\n")
	r.wantPush(t, 403, "C2 (the replaced path has no pin)")
	if got := r.remoteRef(t, r.pin.Ref); got != c1 {
		t.Fatalf("remote moved to %q", got)
	}
}

// A path the approved commit did not change is outside the map: being absent
// from a later tree is not an approved deletion.
func TestPinnedExceptionDoesNotApproveADeletionOutsideTheMap(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, pinPath, "print('release')\n")
	c1, _ := r.grant(t, ".github/**")
	r.start(t)
	r.wantPush(t, 200, "C1")
	git(t, r.work, "rm", "-q", ".github/ci.yml")
	git(t, r.work, "commit", "-m", "rm ci")
	r.wantPush(t, 403, "delete of an unapproved protected file")
	if got := r.remoteRef(t, r.pin.Ref); got != c1 {
		t.Fatalf("remote moved to %q", got)
	}
}

// A grant with no recorded map keeps its old meaning: that exact commit only.
func TestExceptionWithoutPinsCoversOnlyItsExactCommit(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, pinPath, "print('release')\n")
	c1, _ := r.grant(t, pinPath)
	r.pin.RecordPins = nil
	r.start(t)
	r.wantPush(t, 200, "C1")
	r.write(t, "src/app.go", "package app\n")
	r.wantPush(t, 403, "C2")
	if got := r.remoteRef(t, r.pin.Ref); got != c1 {
		t.Fatalf("remote moved to %q", got)
	}
}

// No push goes out under an exception whose approved content was not stored.
func TestPushRefusedWhenTheApprovedContentCannotBeRecorded(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, pinPath, "print('release')\n")
	r.grant(t, pinPath)
	r.pin.RecordPins = func(context.Context, string, string, map[string]PathPin) error { return errors.New("server down") }
	r.start(t)
	r.wantPush(t, 503, "C1")
	if got := r.remoteRef(t, r.pin.Ref); got != "" {
		t.Fatalf("remote gained %q", got)
	}
}

func TestPathPinValidity(t *testing.T) {
	t.Parallel()
	oid := strings.Repeat("a", 40)
	for pin, want := range map[PathPin]bool{
		{Mode: "100644", OID: oid}:                true,
		{Mode: "100755", OID: oid}:                true,
		{Deleted: true}:                           true,
		{}:                                        false,
		{Mode: "100644"}:                          false,
		{Mode: "120000", OID: oid}:                false,
		{Mode: "40000", OID: oid}:                 false,
		{Mode: "100644", OID: "xyz"}:              false,
		{Deleted: true, Mode: "100644", OID: oid}: false,
	} {
		if got := pin.Valid(); got != want {
			t.Errorf("%+v.Valid() = %v, want %v", pin, got, want)
		}
	}
}

// An approved edit is not an approved deletion.
func TestPinnedExceptionRefusesDeletingAnApprovedFile(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.write(t, ".github/ci.yml", "approved\n")
	c1, _ := r.grant(t, ".github/ci.yml")
	r.start(t)
	r.wantPush(t, 200, "C1")
	git(t, r.work, "rm", "-q", ".github/ci.yml")
	git(t, r.work, "commit", "-m", "rm")
	r.wantPush(t, 403, "delete")
	if got := r.remoteRef(t, r.pin.Ref); got != c1 {
		t.Fatalf("remote moved to %q", got)
	}
}

func TestPinnedExceptionMatchesApprovedDeletionOnly(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	git(t, r.work, "rm", "-q", ".github/ci.yml")
	git(t, r.work, "commit", "-m", "rm ci")
	c1, _ := r.grant(t, ".github/ci.yml")
	r.start(t)
	r.wantPush(t, 200, "C1 (approved deletion)")
	r.write(t, "src/app.go", "package app\n")
	r.wantPush(t, 200, "C2 (deletion stays)")
	r.write(t, ".github/ci.yml", "back\n")
	r.wantPush(t, 403, "C3 (re-added)")
	if got := r.remoteRef(t, r.pin.Ref); got == c1 || got == "" || got == r.headSHA(t) {
		t.Fatalf("remote at %q: want C2, behind the re-add", got)
	}
}

func TestPinnedExceptionNeedsALiveScopedException(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]func(e *Exception){
		"expired":         func(e *Exception) { e.ExpiresAt = time.Now().Add(-time.Second) },
		"no expiry":       func(e *Exception) { e.ExpiresAt = time.Time{} },
		"other branch":    func(e *Exception) { e.Ref = "refs/heads/agent/x/other" },
		"other repo":      func(e *Exception) { e.Repo = "43" },
		"path not named":  func(e *Exception) { e.Paths = []string{"AGENTS.md"} },
		"malformed paths": func(e *Exception) { e.Paths = []string{"[", ".github/[x"} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.write(t, pinPath, "print('release')\n")
			_, ex := r.grant(t, pinPath)
			r.start(t)
			r.wantPush(t, 200, "C1")
			r.write(t, "src/app.go", "package app\n")
			tc(ex)
			r.wantPush(t, 403, "C2")
		})
	}
}
