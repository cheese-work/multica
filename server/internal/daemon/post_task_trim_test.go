package daemon

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/localenv"
)

type cancelAfterTrimLog struct {
	cancel context.CancelFunc
	once   sync.Once
}

func (w *cancelAfterTrimLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("post-task artifact removed")) {
		w.once.Do(w.cancel)
	}
	return len(p), nil
}

func TestPostTaskTerminalTrimRetainsActiveAndServedRoots(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mark  bool
		serve bool
	}{
		{name: "active sibling claim", mark: true},
		{name: "running environment service", serve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const workspaceID, taskID, issueID = "workspace-trim", "task-trim", "issue-trim"
			_, envRoot, d := newTerminalReplayTrimFixture(t, workspaceID, taskID, issueID)
			if tc.mark {
				release := d.markActiveEnvRoot(envRoot)
				defer release()
			}
			if tc.serve {
				s, _ := newTestEnvironmentService(t)
				s.detected = []localenv.Environment{{Dir: envRoot, State: localenv.StateRunning}}
				d.environments = s
			}
			d.postTaskTerminalTrim(execenv.TerminalReceipt{
				TaskID: taskID, WorkspaceID: workspaceID, EnvRoot: envRoot,
				Disposition: "completed", AcknowledgedAt: time.Now().UTC(),
			}, execenv.GCMeta{})
			if _, err := os.Stat(filepath.Join(envRoot, "workdir", "node_modules", "cache.bin")); err != nil {
				t.Fatalf("protected root artifact unavailable: %v", err)
			}
			meta, err := execenv.ReadGCMeta(envRoot)
			if err != nil {
				t.Fatalf("read root metadata: %v", err)
			}
			if meta.TerminalReceipt != nil {
				t.Fatalf("protected root received terminal receipt: %+v", meta.TerminalReceipt)
			}
		})
	}
}

func TestPostTaskTerminalTrimRetainsReplacementAtClaimedPath(t *testing.T) {
	const workspaceID, taskID, issueID = "workspace-trim", "task-trim", "issue-trim"
	_, originalRoot, d := newTerminalReplayTrimFixture(t, workspaceID, taskID, issueID)
	_, replacementRoot, _ := newTerminalReplayTrimFixture(t, workspaceID, taskID, issueID)
	movedRoot := originalRoot + ".moved"

	d.postTaskTerminalTrimWithRootHook(execenv.TerminalReceipt{
		TaskID: taskID, WorkspaceID: workspaceID, EnvRoot: originalRoot,
		Disposition: "completed", AcknowledgedAt: time.Now().UTC(),
	}, execenv.GCMeta{}, func() {
		if err := os.Rename(originalRoot, movedRoot); err != nil {
			t.Fatalf("move claimed root: %v", err)
		}
		if err := os.Rename(replacementRoot, originalRoot); err != nil {
			t.Fatalf("replace claimed path: %v", err)
		}
	})

	for _, root := range []string{movedRoot, originalRoot} {
		if _, err := os.Stat(filepath.Join(root, "workdir", "node_modules", "cache.bin")); err != nil {
			t.Errorf("root artifact at %s was removed after replacement: %v", root, err)
		}
	}
}

func TestSweepTaskArtifactsPinnedStopsOnBudgetCancellation(t *testing.T) {
	_, envRoot, d := newTerminalReplayTrimFixture(t, "workspace-trim", "task-trim", "issue-trim")
	root, err := os.OpenRoot(envRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	removed, reclaimed, complete := d.sweepTaskArtifactsPinned(
		ctx, root, envRoot,
		newArtifactMatcher(d.cfg.GCArtifactPatterns, execenv.ManagedReclaimableArtifactSubpaths()),
	)
	if removed != 0 || reclaimed != 0 || complete {
		t.Fatalf("cancelled sweep = removed:%d reclaimed:%d complete:%t, want 0/0/incomplete", removed, reclaimed, complete)
	}
	if _, err := os.Stat(filepath.Join(envRoot, "workdir", "node_modules", "cache.bin")); err != nil {
		t.Fatalf("cancelled sweep removed data: %v", err)
	}
}

func TestSweepTaskArtifactsPinnedStopsBetweenEntriesWhenBudgetExpires(t *testing.T) {
	_, envRoot, d := newTerminalReplayTrimFixture(t, "workspace-trim", "task-trim", "issue-trim")
	workdir := filepath.Join(envRoot, "workdir")
	for _, name := range []string{".next", "node_modules"} {
		path := filepath.Join(workdir, name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "cache.bin"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(envRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	d.cfg.GCArtifactPatterns = []string{".next", "node_modules"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.logger = slog.New(slog.NewTextHandler(&cancelAfterTrimLog{cancel: cancel}, nil))

	removed, _, complete := d.sweepTaskArtifactsPinned(
		ctx, root, envRoot,
		newArtifactMatcher(d.cfg.GCArtifactPatterns, execenv.ManagedReclaimableArtifactSubpaths()),
	)
	if removed != 1 || complete {
		t.Fatalf("expired sweep = removed:%d complete:%t, want exactly one entry and incomplete", removed, complete)
	}
	remaining := 0
	for _, name := range []string{".next", "node_modules"} {
		if _, err := os.Stat(filepath.Join(workdir, name)); err == nil {
			remaining++
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat %s: %v", name, err)
		}
	}
	if remaining != 1 {
		t.Fatalf("remaining artifact entries = %d, want 1", remaining)
	}
}

func TestPostTaskTerminalTrimRetainsLinkedArtifactTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation is not reliably available on Windows")
	}
	_, envRoot, d := newTerminalReplayTrimFixture(t, "workspace-trim", "task-trim", "issue-trim")
	linkedArtifact := filepath.Join(envRoot, "workdir", "node_modules")
	if err := os.RemoveAll(linkedArtifact); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "cache.bin")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, linkedArtifact); err != nil {
		t.Fatal(err)
	}
	d.postTaskTerminalTrim(execenv.TerminalReceipt{
		TaskID: "task-trim", WorkspaceID: "workspace-trim", EnvRoot: envRoot,
		Disposition: "completed", AcknowledgedAt: time.Now().UTC(),
	}, execenv.GCMeta{})
	if _, err := os.Lstat(linkedArtifact); err != nil {
		t.Fatalf("linked artifact entry was removed: %v", err)
	}
	if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "outside" {
		t.Fatalf("linked artifact target changed: data=%q error=%v", got, err)
	}
}
