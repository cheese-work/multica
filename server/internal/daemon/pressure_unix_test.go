//go:build linux || darwin

package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProbeFilesystems_MissingPathUsesNearestParent(t *testing.T) {
	got := probeFilesystems([]string{filepath.Join(t.TempDir(), "not", "yet", "here")})
	if len(got) != 1 || got[0].Err != nil || got[0].Total == 0 {
		t.Fatalf("missing path must probe its parent volume: %+v", got)
	}
}

func TestProbeFilesystems_InaccessiblePathTrips(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode 000 directory")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	got := probeFilesystems([]string{filepath.Join(locked, "child")})
	if len(got) != 1 || got[0].Err == nil {
		t.Fatalf("an inaccessible path must be a probe error: %+v", got)
	}
	if lvl, _ := classifyFS(got[0]); lvl != pressureTrip {
		t.Fatalf("probe error classified %v, want trip", lvl)
	}
}
