package daemon

import (
	"context"
	"fmt"
	"time"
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

// cleanupLeaseClient is the supervisor's cleanup lease, offered by the same
// service connection as ownership.
type cleanupLeaseClient interface {
	AcquireCleanup(context.Context) (granted bool, reason string, err error)
	ReleaseCleanup(context.Context) error
}

const gcLeaseReleaseTimeout = 5 * time.Second

// gcExclusive runs one destructive operation (fn) under the supervisor's
// cleanup lease and reports whether it ran. The lease is granted only while
// this generation is alone and proven complete, and the supervisor admits no
// other generation until it is released, so no generation can open between the
// check and the deletion. A standalone daemon has no peer and runs fn at once.
// Leases nest: only the outermost call talks to the supervisor. dryRun skips
// the lease because a preview deletes nothing. A refusal skips fn and the next
// GC cycle retries, which is how cleanup resumes after the drainer exits.
func (d *Daemon) gcExclusive(ctx context.Context, dryRun bool, phase string, fn func()) bool {
	if dryRun {
		fn()
		return true
	}
	if ctx.Err() != nil || d.cleanupUnconfirmed.Load() {
		return false
	}
	client := d.ownership()
	if client == nil {
		fn()
		return true
	}
	lease, ok := client.(cleanupLeaseClient)
	if !ok {
		d.logger.Warn("gc: supervisor offers no cleanup lease; cleanup suppressed", "phase", phase)
		return false
	}

	d.gcLeaseMu.Lock()
	if d.gcLeaseDepth == 0 {
		acquireCtx, cancel := context.WithTimeout(ctx, supervisorOwnershipTimeout)
		granted, reason, err := lease.AcquireCleanup(acquireCtx)
		cancel()
		if err != nil || !granted {
			d.gcLeaseMu.Unlock()
			if err != nil {
				reason = err.Error()
			}
			d.logger.Info("gc: destructive cleanup suppressed", "phase", phase, "reason", reason)
			return false
		}
	}
	d.gcLeaseDepth++
	d.gcLeaseMu.Unlock()
	if d.gcLeaseHook != nil {
		d.gcLeaseHook(phase)
	}

	defer func() {
		d.gcLeaseMu.Lock()
		defer d.gcLeaseMu.Unlock()
		d.gcLeaseDepth--
		if d.gcLeaseDepth > 0 {
			return
		}
		// Release even when ctx was cancelled: an unreleased lease would keep
		// every other generation out until this one disconnects.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gcLeaseReleaseTimeout)
		defer cancel()
		if err := lease.ReleaseCleanup(releaseCtx); err != nil {
			d.logger.Warn("gc: release cleanup lease failed", "phase", phase, "error", err)
		}
	}()
	fn()
	return true
}
