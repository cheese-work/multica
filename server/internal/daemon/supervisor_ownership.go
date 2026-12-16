package daemon

import (
	"context"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// Task ownership across overlapping worker generations.
//
// While two generations of one profile run under a supervisor, each holds only
// its own tasks, but the server sees one daemon. Anything built on "the tasks
// this process holds" (claim recovery, the heartbeat live set, orphan recovery,
// cancel and steer hints) must use the union of every generation's tasks, and
// must do nothing destructive when that union cannot be proven complete. The
// supervisor is the source of truth: it already charges every claimed task to a
// generation, and generations publish what only they can vouch for.

const supervisorOwnershipTimeout = 2 * time.Second

// ownershipClient is the part of the supervisor service client that carries
// ownership facts and control signals.
type ownershipClient interface {
	PublishOwnership(context.Context, supervisor.OwnershipFacts) error
	OwnershipUnion(context.Context) (supervisor.OwnershipUnion, error)
	RouteSignal(context.Context, supervisor.ControlSignal) (supervisor.RouteResult, error)
	SetSignalHandler(func(supervisor.ControlSignal))
}

// ownership returns the supervisor's ownership service for a supervised
// worker, or nil for a standalone daemon, where this process is the only owner.
func (d *Daemon) ownership() ownershipClient {
	if !d.cfg.WorkerMode {
		return nil
	}
	client, _ := d.cfg.BudgetClient.(ownershipClient)
	return client
}

// attachOwnershipSignals makes signals the supervisor routes here reach the
// task watchers of this generation.
func (d *Daemon) attachOwnershipSignals() {
	if client := d.ownership(); client != nil {
		client.SetSignalHandler(d.receiveControlSignal)
	}
}

// ownershipUnion returns what every other generation holds. ok is false when
// the supervisor could not answer; callers must then treat peers as unknown.
func (d *Daemon) ownershipUnion(ctx context.Context) (union supervisor.OwnershipUnion, ok bool) {
	client := d.ownership()
	if client == nil {
		return supervisor.OwnershipUnion{Complete: true}, true
	}
	ctx, cancel := context.WithTimeout(ctx, supervisorOwnershipTimeout)
	defer cancel()
	union, err := client.OwnershipUnion(ctx)
	if err != nil {
		d.logger.Debug("ownership: supervisor union unavailable", "error", err)
		return supervisor.OwnershipUnion{}, false
	}
	return union, true
}

// publishOwnership tells the supervisor what this generation can vouch for.
// Calls are serialised so a later fact is never overtaken by an earlier one.
func (d *Daemon) publishOwnership(ctx context.Context) {
	client := d.ownership()
	if client == nil {
		return
	}
	d.ownershipPublishMu.Lock()
	defer d.ownershipPublishMu.Unlock()
	d.ownershipSeq++
	ctx, cancel := context.WithTimeout(ctx, supervisorOwnershipTimeout)
	defer cancel()
	running := d.runningTasks.Load()
	facts := supervisor.OwnershipFacts{Seq: d.ownershipSeq, Complete: !d.cleanupUnconfirmed.Load(), RunningTasks: &running}
	if err := client.PublishOwnership(ctx, facts); err != nil {
		d.logger.Warn("ownership: publish to supervisor failed", "error", err)
	}
}

// noteRunningChanged republishes the running count after a provider session
// starts or ends, so the supervisor's task totals follow it. The count is read
// under the publish lock, so the last publication always carries the latest.
func (d *Daemon) noteRunningChanged() {
	if d.ownership() != nil {
		go d.publishOwnership(context.Background())
	}
}

// markCleanupUnconfirmed records that this generation can no longer prove it
// knows every process it started, and tells the supervisor so peers stop
// treating its absence of tasks as proof.
func (d *Daemon) markCleanupUnconfirmed() {
	d.cleanupUnconfirmed.Store(true)
	if d.ownership() != nil {
		go d.publishOwnership(context.Background())
	}
}

// dispatchTaskSignal delivers a server hint about one task to the generation
// that owns it. The WebSocket belongs to the active generation, so a hint for a
// task of a draining one has to cross to its owner; the per-task status poll
// stays as the fallback when it cannot.
func (d *Daemon) dispatchTaskSignal(kind supervisor.ControlSignalKind, taskID string) {
	client := d.ownership()
	if client == nil {
		d.receiveControlSignal(supervisor.ControlSignal{Kind: kind, TaskID: taskID})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorOwnershipTimeout)
	defer cancel()
	res, err := client.RouteSignal(ctx, supervisor.ControlSignal{Kind: kind, TaskID: taskID})
	if err != nil || res.Error != "" {
		d.logger.Debug("ownership: control signal not routed; per-task poll is the fallback",
			"task_id", taskID, "error", err, "route_error", res.Error)
	}
	if err != nil || res.Local || res.Owner == "" {
		// Ours, unowned, or the supervisor is unreachable: handle here, which
		// is a no-op when nothing here watches the task.
		d.receiveControlSignal(supervisor.ControlSignal{Kind: kind, TaskID: taskID})
	}
}

// receiveControlSignal wakes the local watchers of a task.
func (d *Daemon) receiveControlSignal(sig supervisor.ControlSignal) {
	switch sig.Kind {
	case supervisor.SignalTaskTerminal:
		d.taskTerminalSignals.notify(sig.TaskID)
	case supervisor.SignalTaskSupplement:
		d.taskSupplementSignals.notify(sig.TaskID)
	}
}

// recoverOrphans asks the server to fail the dispatched and running tasks of a
// runtime this process just registered. During overlap those tasks belong to
// another live generation, so the call is skipped unless the supervisor proves
// no other generation survives; the server's own stale-heartbeat sweep remains
// the backstop for a task that is truly orphaned.
func (d *Daemon) recoverOrphans(ctx context.Context, runtimeID string) error {
	if d.recoveryDeferred.Load() {
		// A supervised candidate registers before the supervisor can vouch for
		// its peers. Its incumbent's live tasks share these runtime IDs.
		d.logger.Info("recover-orphans deferred until the worker is committed", "runtime_id", runtimeID)
		return nil
	}
	if d.ownership() != nil {
		union, ok := d.ownershipUnion(ctx)
		if !ok || !union.Complete || len(union.Generations) > 0 {
			d.logger.Info("recover-orphans skipped: another worker generation may own tasks on this runtime",
				"runtime_id", runtimeID, "supervisor_reachable", ok, "other_generations", len(union.Generations))
			return nil
		}
	}
	return d.client.RecoverOrphans(ctx, runtimeID)
}

// recoverTrackedOrphans runs the startup recovery that recoverOrphans deferred,
// now that the ownership client can say whether another generation survives.
func (d *Daemon) recoverTrackedOrphans(ctx context.Context) {
	d.recoveryDeferred.Store(false)
	d.mu.Lock()
	var runtimeIDs []string
	for _, ws := range d.workspaces {
		runtimeIDs = append(runtimeIDs, ws.runtimeIDs...)
	}
	d.mu.Unlock()
	for _, rid := range runtimeIDs {
		if err := d.recoverOrphans(ctx, rid); err != nil {
			d.logger.Warn("recover-orphans failed", "runtime_id", rid, "error", err)
		}
	}
}
