package daemon

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// defaultUpdateDrainTimeout bounds how long a held update stops new claims
// (CHE-12869). A task that never finishes cannot wedge the machine's claims
// past it; the update stays held and installs whenever the daemon next idles.
const defaultUpdateDrainTimeout = time.Hour

// minUpdateDrainOfferGrace is the floor of how long a held update may go
// without being re-offered before it stops holding claims.
const minUpdateDrainOfferGrace = time.Minute

// updateDrain records that a held update is draining the daemon: while it is
// active no new task is claimed, so in-flight work can reach zero. It is
// immutable; a re-offer swaps in a copy with a fresh lastOffer.
type updateDrain struct {
	id        string
	startedAt time.Time
	lastOffer time.Time
}

// queuedServerUpdate is a deferrable update from the Runtimes page that
// arrived while agent work was running. The daemon holds it — without pausing
// claims — and starts it the moment its last task finishes.
//
// While held it drains: updateDrainActive stops new claims (CHE-12869) until
// the update installs, is withdrawn, stops being re-offered, or the drain
// timeout expires. Without that a busy daemon refills itself forever.
//
// The daemon holds at most one, and refuses a different update while holding
// or installing one. One daemon is one machine, so this is what keeps a
// machine to a single update even when its runtimes span several workspaces.
//
// The server stays the source of truth: it re-offers a waiting update on every
// heartbeat (so a restarted daemon picks it up again) and refuses the
// "scheduled" / "running" reports with 409 once it was cancelled or expired.
// The daemon installs only after the server accepted "running".
type queuedServerUpdate struct {
	runtimeID     string
	id            string
	targetVersion string
	// reportedTasks is the task count last reported as "scheduled", or -1.
	reportedTasks int64
	// installing is set once the server accepted "running". The update stays
	// held while it installs, so a re-offer that was already in flight is
	// recognised as the same update rather than refused as a second one.
	installing bool
}

const errAnotherUpdateQueued = "another runtime update is already queued or in progress on this machine"

func (d *Daemon) handleQueuedUpdate(ctx context.Context, runtimeID string, update *PendingUpdate) {
	d.queuedUpdateMu.Lock()
	defer d.queuedUpdateMu.Unlock()

	held := d.queuedUpdate
	if held != nil && !held.installing && held.id == update.ID {
		d.refreshUpdateDrain(held.id)
	}
	if held != nil && held.installing {
		// A re-offer of the installing update is ignored, not refused.
		if held.id != update.ID {
			_ = d.reportUpdateResult(ctx, runtimeID, update.ID, map[string]any{
				"status": "failed",
				"error":  errAnotherUpdateQueued,
			})
		}
		return
	}
	if held != nil && held.id != update.ID {
		// The held update may have been cancelled or expired since; a
		// refused "scheduled" report says so and frees the slot.
		if !isUpdateWithdrawn(d.reportQueuedUpdateWaiting(ctx, held)) {
			_ = d.reportUpdateResult(ctx, runtimeID, update.ID, map[string]any{
				"status": "failed",
				"error":  errAnotherUpdateQueued,
			})
			return
		}
		d.dropQueuedUpdateLocked()
		held = nil
	}
	if held == nil {
		if d.updating.Load() {
			_ = d.reportUpdateResult(ctx, runtimeID, update.ID, map[string]any{
				"status": "failed",
				"error":  errAnotherUpdateQueued,
			})
			return
		}
		d.queuedUpdate = &queuedServerUpdate{
			runtimeID:     runtimeID,
			id:            update.ID,
			targetVersion: update.TargetVersion,
			reportedTasks: -1,
		}
		d.startUpdateDrain(update.ID)
	}
	d.tryQueuedUpdateLocked(ctx)
}

// finishActiveTask ends a task's activeTasks slot and, when the daemon just
// became idle, starts a held update.
func (d *Daemon) finishActiveTask() {
	if d.activeTasks.Add(-1) == 0 {
		go func() {
			d.queuedUpdateMu.Lock()
			defer d.queuedUpdateMu.Unlock()
			d.tryQueuedUpdateLocked(d.recoveryContext())
		}()
	}
}

func (d *Daemon) tryQueuedUpdateLocked(ctx context.Context) {
	held := d.queuedUpdate
	if held == nil || held.installing {
		return
	}

	switch d.tryBeginServerUpdate(ctx) {
	case serverUpdateAlreadyRunning:
		// Auto-update owns the machine; the next offer tries again.
		return
	case serverUpdateRuntimeBusy:
		if active := d.activeTasks.Load(); active != held.reportedTasks {
			d.logger.Info("update queued until the daemon is idle", "runtime_id", held.runtimeID, "update_id", held.id, "active_tasks", active)
			err := d.reportQueuedUpdateWaiting(ctx, held)
			switch {
			case err == nil:
				held.reportedTasks = active
			case isUpdateWithdrawn(err):
				d.dropQueuedUpdateLocked()
			}
		}
		return
	}

	// Idle, with claims paused. Install only if the server still wants it.
	err := d.reportUpdateResult(ctx, held.runtimeID, held.id, map[string]any{"status": "running"})
	if err != nil {
		d.releaseClaimBarrier()
		d.updating.Store(false)
		if isUpdateWithdrawn(err) {
			d.logger.Info("queued update dropped: cancelled or expired", "runtime_id", held.runtimeID, "update_id", held.id)
			d.dropQueuedUpdateLocked()
		}
		return
	}
	held.installing = true
	// The claim barrier now owns the pause; the drain is done.
	d.updateDrain.Store(nil)
	d.logger.Info("CLI update requested", "runtime_id", held.runtimeID, "update_id", held.id, "target_version", held.targetVersion)
	go func() {
		d.runAcquiredServerUpdate(ctx, held.runtimeID, held.id, held.targetVersion)
		// Reached on failure; a successful install restarts the daemon.
		d.queuedUpdateMu.Lock()
		if d.queuedUpdate == held {
			d.dropQueuedUpdateLocked()
		}
		d.queuedUpdateMu.Unlock()
	}()
}

// dropQueuedUpdateLocked forgets the held update and releases its drain.
// Callers hold queuedUpdateMu.
func (d *Daemon) dropQueuedUpdateLocked() {
	d.queuedUpdate = nil
	d.updateDrain.Store(nil)
}

func (d *Daemon) updateNow() time.Time {
	if d.updateClock != nil {
		return d.updateClock()
	}
	return time.Now()
}

// updateDrainTimeout returns the drain bound: zero selects the default and a
// negative value disables draining.
func (d *Daemon) updateDrainTimeout() time.Duration {
	if d.cfg.UpdateDrainTimeout == 0 {
		return defaultUpdateDrainTimeout
	}
	return d.cfg.UpdateDrainTimeout
}

// updateDrainOfferGrace is how long a held update may go un-offered. The
// server re-offers a waiting update on every heartbeat, so silence means it
// was cancelled or expired and the daemon would otherwise only learn at its
// next report.
func (d *Daemon) updateDrainOfferGrace() time.Duration {
	grace := 4 * d.cfg.HeartbeatInterval
	if grace < minUpdateDrainOfferGrace {
		grace = minUpdateDrainOfferGrace
	}
	return grace
}

func (d *Daemon) startUpdateDrain(id string) {
	now := d.updateNow()
	d.updateDrain.Store(&updateDrain{id: id, startedAt: now, lastOffer: now})
}

// refreshUpdateDrain records a re-offer without restarting the drain window,
// so an expired drain is not re-armed by the next heartbeat.
func (d *Daemon) refreshUpdateDrain(id string) {
	cur := d.updateDrain.Load()
	if cur == nil || cur.id != id {
		return
	}
	d.updateDrain.Store(&updateDrain{id: cur.id, startedAt: cur.startedAt, lastOffer: d.updateNow()})
}

// updateDrainActive reports whether a held update is draining the daemon, so
// new claims must wait. It is lock-free: tryEnterClaim calls it under claimMu.
func (d *Daemon) updateDrainActive() bool {
	cur := d.updateDrain.Load()
	if cur == nil {
		return false
	}
	timeout := d.updateDrainTimeout()
	if timeout < 0 {
		return false
	}
	now := d.updateNow()
	return now.Sub(cur.startedAt) < timeout && now.Sub(cur.lastOffer) <= d.updateDrainOfferGrace()
}

func (d *Daemon) reportQueuedUpdateWaiting(ctx context.Context, held *queuedServerUpdate) error {
	return d.reportUpdateResult(ctx, held.runtimeID, held.id, map[string]any{
		"status":       "scheduled",
		"active_tasks": d.activeTasks.Load(),
	})
}

// isUpdateWithdrawn reports the server refusing a held update: cancelled,
// expired or finished (409), or gone (404).
func isUpdateWithdrawn(err error) bool {
	var reqErr *requestError
	return errors.As(err, &reqErr) && (reqErr.StatusCode == http.StatusConflict || reqErr.StatusCode == http.StatusNotFound)
}
