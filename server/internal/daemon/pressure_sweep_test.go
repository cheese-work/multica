package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

func TestRunPressureSweep_ReclaimsInactiveSandboxHomeCaches(t *testing.T) {
	const wsID = "ws-pressure"
	d := newGCTestDaemon(t, http.NewServeMux())

	meta := &execenv.GCMeta{
		Kind:        execenv.GCKindIssue,
		IssueID:     "iss-1",
		WorkspaceID: wsID,
		TaskID:      "11111111-1111-1111-1111-111111111111",
		CompletedAt: time.Now().Add(-time.Minute),
	}
	taskDir := createTaskDir(t, d.cfg.WorkspacesRoot, wsID, "t-sweep", meta)
	cache := filepath.Join(taskDir, "home", ".cache", "go-build", "obj")
	keep := filepath.Join(taskDir, "home", ".claude", "credentials.json")
	for _, p := range []string{cache, keep} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, 8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	freed := d.runPressureSweep(t.Context())
	if freed <= 0 {
		t.Fatalf("sweep freed %d bytes", freed)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "home", ".cache")); !os.IsNotExist(err) {
		t.Fatalf("home/.cache survived the sweep: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("sweep touched session state: %v", err)
	}
}

func TestRequestPressureSweep_DisabledGCNeverDeletes(t *testing.T) {
	d := newGCTestDaemon(t, http.NewServeMux())
	d.cfg.GCEnabled = false
	d.requestPressureSweep(t.Context(), pressureTrip)
	if d.pressureSweeping.Load() {
		t.Fatal("sweep started although GC is disabled")
	}
}
