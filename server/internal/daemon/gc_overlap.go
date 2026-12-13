package daemon

import (
	"context"
	"fmt"
)

// Destructive cleanup during worker-generation overlap.
//
// While a supervisor runs two generations of one profile, each only knows its
// own tasks, environments and repo users, so a cleanup decision made from one
// generation's view can delete what the other still uses. Cleanup therefore
// runs only when this process is the sole generation and can prove it knows
// everything it owns. It resumes by itself once the other generation exits:
// nothing is queued, the next cycle simply passes the check.

// gcSuppressionReason returns why destructive cleanup must not run now, or ""
// when it may. A supervisor that cannot answer, a peer that has not published
// complete facts and a peer with a claim in flight all suppress it: missing
// proof is never read as "nothing else is running".
func (d *Daemon) gcSuppressionReason(ctx context.Context) string {
	if d.cleanupUnconfirmed.Load() {
		return "cleanup of an earlier task is unconfirmed"
	}
	union, ok := d.ownershipUnion(ctx)
	switch {
	case !ok:
		return "supervisor ownership is unavailable"
	case len(union.Generations) > 0:
		return fmt.Sprintf("%d other worker generation(s) are open", len(union.Generations))
	case !union.Complete:
		return "worker generation ownership is incomplete"
	}
	return ""
}

// gcMayRun reports whether destructive cleanup may proceed, logging the reason
// when it may not. Call it again before each destructive phase: a generation
// can open between the start of a cycle and the phase that deletes.
func (d *Daemon) gcMayRun(ctx context.Context, phase string) bool {
	if ctx.Err() != nil {
		return false
	}
	reason := d.gcSuppressionReason(ctx)
	if reason == "" {
		return true
	}
	d.logger.Info("gc: destructive cleanup suppressed", "phase", phase, "reason", reason)
	return false
}
