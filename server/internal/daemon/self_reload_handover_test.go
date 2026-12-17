package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// handoverCaller is the supervisor service client of a supervised worker, as
// far as a reload is concerned.
type handoverCaller struct {
	DaemonBudget
	calls  atomic.Int32
	result supervisor.HandoverRequestResult
	err    error
}

func (h *handoverCaller) RequestHandover(context.Context) (supervisor.HandoverRequestResult, error) {
	h.calls.Add(1)
	return h.result, h.err
}

func newSupervisedReloadDaemon(t *testing.T, caller *handoverCaller) (*Daemon, *atomic.Int32) {
	t.Helper()
	d, restartCalls := newSelfReloadTestDaemon(t, "0.3.7")
	d.cfg.WorkerMode = true
	if caller != nil {
		d.cfg.BudgetClient = caller
	}
	return d, restartCalls
}

// A supervised worker that finds a new binary on disk asks its supervisor for
// a handover. It never cancels itself: the supervisor sees a cancelled worker
// as a lost one, and tasks must keep running.
func TestTrySelfReload_WorkerRoutesToHandover(t *testing.T) {
	caller := &handoverCaller{result: supervisor.HandoverRequestResult{Requested: true}}
	d, restartCalls := newSupervisedReloadDaemon(t, caller)
	stubSelfVersion(t, "0.3.8", nil)

	d.trySelfReload(context.Background())

	if caller.calls.Load() != 1 {
		t.Fatalf("handover requests = %d, want 1", caller.calls.Load())
	}
	if restartCalls.Load() != 0 || d.RestartBinary() != "" {
		t.Fatalf("worker restarted itself (cancel=%d, binary=%q); it must hand over instead", restartCalls.Load(), d.RestartBinary())
	}
	if claimsPaused(t, d) {
		t.Fatal("a handover request must not pause claims; the supervisor quiesces the worker itself")
	}
	if d.reloadPending() == "" {
		t.Fatal("reload pending reason not recorded for /health")
	}
	if d.updating.Load() {
		t.Fatal("update ownership still held after the request")
	}
}

// A request that fails, or a supervisor that declines, leaves the worker where
// it is. The next tick asks again.
func TestTrySelfReload_WorkerKeepsRunningWhenHandoverFails(t *testing.T) {
	for name, caller := range map[string]*handoverCaller{
		"call error": {err: errors.New("supervisor gone")},
		"declined":   {result: supervisor.HandoverRequestResult{Requested: false, Reason: "supervisor is stopping"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, restartCalls := newSupervisedReloadDaemon(t, caller)
			stubSelfVersion(t, "0.3.8", nil)

			d.trySelfReload(context.Background())
			d.trySelfReload(context.Background())

			if caller.calls.Load() != 2 {
				t.Fatalf("handover requests = %d, want one per tick", caller.calls.Load())
			}
			if restartCalls.Load() != 0 || d.RestartBinary() != "" {
				t.Fatal("a failed handover must not fall back to cancelling a supervised worker")
			}
			if claimsPaused(t, d) || d.updating.Load() {
				t.Fatal("claims paused or update ownership leaked after a failed handover")
			}
		})
	}
}

// A worker whose client cannot request a handover has no safe reload.
func TestTrySelfReload_WorkerWithoutHandoverClientDoesNotRestart(t *testing.T) {
	d, restartCalls := newSupervisedReloadDaemon(t, nil)
	stubSelfVersion(t, "0.3.8", nil)

	d.trySelfReload(context.Background())

	if restartCalls.Load() != 0 || d.RestartBinary() != "" {
		t.Fatal("worker without a handover client cancelled itself")
	}
}

// The standalone daemon keeps its restart: same barrier, same re-exec.
func TestTrySelfReload_StandaloneKeepsRestartFallback(t *testing.T) {
	d, restartCalls := newSelfReloadTestDaemon(t, "0.3.7")
	d.cfg.BudgetClient = &handoverCaller{}
	stubSelfVersion(t, "0.3.8", nil)

	d.trySelfReload(context.Background())

	if restartCalls.Load() != 1 || d.RestartBinary() == "" {
		t.Fatalf("standalone daemon did not restart (cancel=%d)", restartCalls.Load())
	}
}

// Auto-reload and auto-update stay off for a supervised worker. The routing
// above is dormant until a later step qualifies it.
func TestSupervisedWorkerConfigKeepsAutoReloadOff(t *testing.T) {
	cfg := supervisedWorkerConfig(Config{AutoReloadEnabled: true, AutoUpdateEnabled: true, StartPaused: true})
	if cfg.AutoReloadEnabled || cfg.AutoUpdateEnabled {
		t.Fatalf("auto-reload=%v auto-update=%v, want both off", cfg.AutoReloadEnabled, cfg.AutoUpdateEnabled)
	}
	if !cfg.WorkerMode || cfg.StartPaused || cfg.BudgetClient != nil {
		t.Fatalf("worker config = %+v", cfg)
	}
}
