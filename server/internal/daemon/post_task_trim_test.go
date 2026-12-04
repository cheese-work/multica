package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/localenv"
)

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
			if _, err := os.Stat(filepath.Join(envRoot, "node_modules", "cache.bin")); err != nil {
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
