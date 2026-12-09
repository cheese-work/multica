package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/containment"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// parseContainmentMode reads MULTICA_CONTAINMENT: off (default) or on. The run
// has one launch hook, which sandbox enforcement on already owns, so the two do
// not combine.
func parseContainmentMode(v string, sbx sandbox.Mode, profileModes ...map[string]string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off", "0", "false":
		return false, nil
	case "on", "1", "true":
		if sbx == sandbox.ModeOn {
			return false, fmt.Errorf("containment cannot be combined with MULTICA_SANDBOX_MODE=on (one launch hook per run)")
		}
		for _, m := range profileModes {
			for profileID, rawMode := range m {
				if strings.EqualFold(strings.TrimSpace(rawMode), string(sandbox.ModeOn)) {
					return false, fmt.Errorf("containment cannot be combined with per-profile sandbox mode on (profile %s, one launch hook per run)", profileID)
				}
			}
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown value %q (want off or on)", v)
	}
}

// parseContainmentCharge reads the per-attempt memory charge in bytes. With
// containment on it is required and positive, because the attempt record must
// carry a real charge; admission (CHE-7168 step 7) supplies it later.
func parseContainmentCharge(v string, on bool) (int64, error) {
	v = strings.TrimSpace(v)
	if !on {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a positive byte count (required when MULTICA_CONTAINMENT=on)", v)
	}
	return n, nil
}

// containmentRun is one attempt's cgroup leaf and the glue the daemon needs
// around it (CHE-7168 plan r13 3.2). A nil *containmentRun is the flag-off path:
// every method is a no-op that changes nothing.
type containmentRun struct {
	leaf *containment.Leaf
}

// beginContainment creates the attempt's leaf and its durable record before any
// process of the attempt exists. The returned context makes the preparation
// helper fork into the leaf. Flag off: (nil, ctx, nil) and nothing touched.
func (d *Daemon) beginContainment(ctx context.Context, task Task) (*containmentRun, context.Context, error) {
	if !d.cfg.Containment {
		return nil, ctx, nil
	}
	root := d.cfg.ContainmentRoot
	if root == "" {
		var err error
		if root, err = containment.DefaultRoot(); err != nil {
			return nil, ctx, fmt.Errorf("containment: %w", err)
		}
	}
	stateDir := d.cfg.ContainmentStateDir
	if stateDir == "" {
		dir, err := cli.ProfileDir(d.cfg.Profile)
		if err != nil {
			return nil, ctx, fmt.Errorf("containment: %w", err)
		}
		stateDir = filepath.Join(dir, "containment", "attempts")
	}
	leaf, err := containment.Create(containment.Options{
		Root:           root,
		StateDir:       stateDir,
		DaemonInstance: fmt.Sprintf("%s:%d:%d", d.cfg.DaemonID, os.Getpid(), d.startedAt.Unix()),
		TaskID:         task.ID,
		// The claim StartTask presents, which a duplicate delivery may have refreshed.
		ClaimGeneration: d.latestClaimGeneration(task),
		// The run profile; CHE-7235 replaces it with the frozen launch-profile ID.
		LaunchProfileID: task.EffectiveProfile(),
		Charge:          d.cfg.ContainmentCharge,
	})
	if err != nil {
		return nil, ctx, fmt.Errorf("containment: %w", err)
	}
	return &containmentRun{leaf: leaf}, execenv.WithLaunchAttach(ctx, leaf.Attach), nil
}

// Hook is the agent CLI's launch hook: it forks the CLI into the leaf. Nil when
// the flag is off, so backendConfig.Launch stays nil as today.
func (r *containmentRun) Hook() agent.LaunchHook {
	if r == nil {
		return nil
	}
	return r.leaf
}

// frontShims puts the blocked-launch shims (docker, tmux, ssh and the rest of
// containment.ShimNames) first on the run's PATH.
func (r *containmentRun) frontShims(agentEnv map[string]string, taskTempDir string) error {
	if r == nil {
		return nil
	}
	dir := filepath.Join(taskTempDir, "containment-bin")
	if err := containment.InstallShims(dir, r.leaf.EventsFile()); err != nil {
		return err
	}
	path, ok := agentEnv["PATH"]
	if !ok {
		path = os.Getenv("PATH")
	}
	agentEnv["PATH"] = dir + string(os.PathListSeparator) + path
	return nil
}

// claimRecorder persists a refreshed claim generation to the attempt record. It
// is nil when the flag is off, which leaves the start path as it is today.
func (r *containmentRun) claimRecorder() func(string) error {
	if r == nil {
		return nil
	}
	return r.leaf.RecordClaim
}

// End releases the leaf. Safe on nil and on repeat.
func (r *containmentRun) End(log *slog.Logger) {
	if r == nil {
		return
	}
	if err := r.leaf.End(); err != nil {
		log.Warn("containment: end leaf", "attempt", r.leaf.Record().Attempt, "error", err)
	}
}
