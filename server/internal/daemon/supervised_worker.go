package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

const (
	// supervisedWorkerStopTimeout bounds how long a stop waits for the daemon's
	// own shutdown (in-flight task cleanup) before reporting it unconfirmed.
	supervisedWorkerStopTimeout = 30 * time.Second
	// supervisedWorkerStartTimeout bounds daemon startup during activation. The
	// supervisor enforces its own, shorter deadline; this only stops a hung
	// startup from outliving it.
	supervisedWorkerStartTimeout = 30 * time.Second
)

// SupervisedWorker adapts a Daemon to the supervisor's worker protocol so the
// handover transaction can start it, hand over to it and stop it.
//
// The phases map onto the protocol one to one:
//
//   - Prepare loads the config, resolves credentials and binds the
//     generation-private task listener. It registers and claims nothing.
//   - Activate starts the daemon and returns only once startup, including
//     runtime registration, succeeded. The daemon then waits at a gate. A
//     candidate whose startup fails fails its activation, so the supervisor
//     never commits it and resumes the incumbent. The supervisor does not
//     serve a candidate before it commits, so nothing here may call it.
//   - The service client the supervisor attaches right after the active
//     acknowledgement is the commit: the budget is attached and the gate
//     opens, so claiming begins here and never earlier.
//   - Quiesce and Resume pause and restore claiming without touching tasks.
//   - Retire follows a successor's commit. The worker is a drainer: it stops
//     registering, heartbeating and polling at once and finishes its tasks.
//   - Shutdown stops the daemon. Only a worker that owns the runtimes
//     deregisters them: the active one, or an incumbent that was merely
//     quiesced. A retired drainer and a candidate that never committed leave
//     them to their successor or incumbent.
//
// Legacy auto-update and self-reload are off: they restart the process by
// cancelling the daemon, which a supervised worker cannot do.
//
// Nothing in the default start path constructs a SupervisedWorker.
type SupervisedWorker struct {
	load   func() (Config, error)
	logger *slog.Logger

	// d is set by Prepare and read by the later callbacks, which the
	// supervisor protocol runs strictly after it.
	d *Daemon

	mu      sync.Mutex
	started bool
	runCtx  context.Context
	stopRun context.CancelFunc
	runDone chan struct{}
	runErr  error

	// startupDone closes once the daemon finished startup and holds at its
	// gate. gate closes at commit.
	startupDone chan struct{}
	gate        chan struct{}

	// committed is true once the supervisor made this worker active. retired is
	// true once a successor committed over it.
	committed atomic.Bool
	retired   atomic.Bool
	// expectExit is set before anything the adapter does that ends the daemon
	// (retire, stop), so that ending is not reported as a failure.
	expectExit atomic.Bool

	// onRunFailed reports an unexpected end of the daemon so the worker
	// process can exit and the supervisor sees it lost.
	onRunFailed func(error)
}

// NewSupervisedWorker returns an adapter. load runs at Prepare, after the
// supervisor channel is adopted, so a direct launch never reaches it. The
// adapter forces WorkerMode and turns legacy update and self-reload off.
func NewSupervisedWorker(load func() (Config, error), logger *slog.Logger) *SupervisedWorker {
	ctx, cancel := context.WithCancel(context.Background())
	return &SupervisedWorker{
		load: load, logger: logger,
		runCtx: ctx, stopRun: cancel,
		runDone:     make(chan struct{}),
		startupDone: make(chan struct{}),
		gate:        make(chan struct{}),
	}
}

// Callbacks returns the supervisor worker callbacks backed by w.
func (w *SupervisedWorker) Callbacks() supervisor.WorkerCallbacks {
	return supervisor.WorkerCallbacks{
		OnPrepared:      w.prepare,
		OnActivate:      w.activate,
		OnServiceClient: w.attach,
		OnQuiesce:       w.quiesce,
		OnResume:        w.resume,
		OnRetire:        w.retire,
		OnShutdown:      w.shutdown,
		OnParentDeath:   w.parentDeath,
	}
}

// supervisedWorkerConfig forces the settings a supervised worker needs. Legacy
// auto-update stays off. Auto-reload stays off too: the handover routing in
// trySelfReload is a dormant seam until a later step qualifies it, and a
// default-on watcher would otherwise start reloading every supervised worker.
func supervisedWorkerConfig(cfg Config) Config {
	cfg.WorkerMode = true
	cfg.StartPaused = false
	cfg.BudgetClient = nil
	cfg.AutoUpdateEnabled = false
	cfg.AutoReloadEnabled = false
	return cfg
}

func (w *SupervisedWorker) prepare() (supervisor.PreparedInfo, error) {
	cfg, err := w.load()
	if err != nil {
		return supervisor.PreparedInfo{}, err
	}
	cfg = supervisedWorkerConfig(cfg)
	d := New(cfg, w.logger)
	if err := d.resolveAuth(); err != nil {
		return supervisor.PreparedInfo{}, err
	}
	addr, err := d.StartTaskListener()
	if err != nil {
		return supervisor.PreparedInfo{}, err
	}
	d.startupGate = w.holdAtGate
	d.recoveryDeferred.Store(true)
	w.mu.Lock()
	w.d = d
	w.mu.Unlock()
	return supervisor.PreparedInfo{
		CLIVersion:     cfg.CLIVersion,
		CLICommit:      cfg.CLICommit,
		TaskListenAddr: addr,
		Ready:          true,
	}, nil
}

// holdAtGate is the daemon's startup gate: startup succeeded, now wait for the
// commit.
func (w *SupervisedWorker) holdAtGate(ctx context.Context) error {
	close(w.startupDone)
	select {
	case <-w.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	// Startup recovery was deferred. With the ownership client attached the
	// supervisor can say whether a peer generation still holds tasks. It fails
	// the server's dispatched and running tasks on these runtimes, so it runs
	// here, before the daemon starts polling: a task claimed first would be
	// failed by it.
	if d := w.daemon(); d != nil {
		d.recoverTrackedOrphans(ctx)
	}
	return nil
}

func (w *SupervisedWorker) activate(ctx context.Context, _ uint64) error {
	w.mu.Lock()
	d := w.d
	if d == nil {
		w.mu.Unlock()
		return errors.New("supervised worker activated before it was prepared")
	}
	if w.started {
		w.mu.Unlock()
		return errors.New("supervised worker activated twice")
	}
	w.started = true
	w.mu.Unlock()

	go func() {
		err := d.Run(w.runCtx)
		w.mu.Lock()
		w.runErr = err
		w.mu.Unlock()
		// Only a stop the adapter asked for is expected. The daemon cancelling
		// itself, as its legacy restart does, or returning nil is a lost worker.
		requested := w.expectExit.Load() || w.runCtx.Err() != nil
		close(w.runDone)
		if !requested {
			if err == nil {
				err = errors.New("daemon returned without a stop request")
			}
			w.logger.Error("supervised worker daemon stopped", "error", err)
			if w.onRunFailed != nil {
				w.onRunFailed(err)
			}
		}
	}()

	timeout := time.NewTimer(supervisedWorkerStartTimeout)
	defer timeout.Stop()
	select {
	case <-w.startupDone:
		return nil
	case <-w.runDone:
		w.mu.Lock()
		err := w.runErr
		w.mu.Unlock()
		w.retireOnFailedActivation(d)
		if err == nil {
			err = errors.New("daemon stopped during activation")
		}
		return fmt.Errorf("daemon startup failed: %w", err)
	case <-ctx.Done():
		w.retireOnFailedActivation(d)
		return ctx.Err()
	case <-timeout.C:
		w.retireOnFailedActivation(d)
		return errors.New("daemon startup did not finish in time")
	}
}

// retireOnFailedActivation stops a candidate that did not become active
// without letting it deregister runtimes its incumbent still serves.
func (w *SupervisedWorker) retireOnFailedActivation(d *Daemon) {
	w.expectExit.Store(true)
	d.RetireControl()
	w.stopRun()
}

// attach receives the supervisor service client, which exists only once the
// worker is active. It is the commit: the budget is attached, ownership is
// published, and the daemon leaves its gate to start claiming.
func (w *SupervisedWorker) attach(client *supervisor.ServiceClient) {
	w.mu.Lock()
	d, started := w.d, w.started
	w.mu.Unlock()
	if d == nil || !started || w.committed.Load() {
		return
	}
	d.cfg.BudgetClient = client
	d.attachOwnershipSignals()
	d.publishOwnership(w.runCtx)
	w.committed.Store(true)
	close(w.gate)
}

func (w *SupervisedWorker) quiesce(ctx context.Context) (supervisor.QuiescedPayload, error) {
	d := w.daemon()
	if d == nil {
		return supervisor.QuiescedPayload{}, errors.New("supervised worker quiesced before it was prepared")
	}
	state, err := d.Quiesce(ctx)
	if err != nil {
		return supervisor.QuiescedPayload{}, err
	}
	return supervisor.QuiescedPayload{
		TaskListenAddr:       state.TaskListenAddr,
		ActiveTasks:          state.ActiveTasks,
		HeldTaskIDs:          state.HeldTaskIDs,
		ClaimRecoveryPending: state.ClaimRecoveryPending,
		Settled:              state.Settled,
	}, nil
}

func (w *SupervisedWorker) resume(ctx context.Context, _ uint64) error {
	d := w.daemon()
	if d == nil {
		return errors.New("supervised worker resumed before it was prepared")
	}
	return d.Resume(ctx)
}

// retire runs after a successor committed. The runtimes belong to the
// successor from here on, so this worker stops registering, heartbeating and
// polling now rather than at Shutdown; its tasks keep running.
func (w *SupervisedWorker) retire() {
	d := w.daemon()
	if d == nil {
		return
	}
	w.retired.Store(true)
	w.expectExit.Store(true)
	d.RetireControl()
}

// ownsRuntimes reports whether stopping this worker should deregister the
// profile's runtimes.
func (w *SupervisedWorker) ownsRuntimes() bool {
	return w.committed.Load() && !w.retired.Load()
}

func (w *SupervisedWorker) shutdown(ctx context.Context) error {
	d := w.daemon()
	if d == nil {
		w.stopRun()
		return nil
	}
	w.expectExit.Store(true)
	if !w.ownsRuntimes() {
		d.RetireControl()
	}
	w.stopRun()
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if !started {
		d.closeTaskListener()
		return nil
	}
	timeout := time.NewTimer(supervisedWorkerStopTimeout)
	defer timeout.Stop()
	select {
	case <-w.runDone:
	case <-ctx.Done():
		return ctx.Err()
	case <-timeout.C:
		return errors.New("supervised worker daemon did not stop in time")
	}
	if !d.ShutdownCleanupConfirmed() {
		return errors.New("supervised worker cleanup unconfirmed")
	}
	return nil
}

// parentDeath stops the daemon when the supervisor is gone. The process is
// about to exit, so this only gives tasks the usual cancellation path.
func (w *SupervisedWorker) parentDeath() {
	w.expectExit.Store(true)
	if d := w.daemon(); d != nil && !w.ownsRuntimes() {
		d.RetireControl()
	}
	w.stopRun()
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if !started {
		return
	}
	select {
	case <-w.runDone:
	case <-time.After(5 * time.Second):
	}
}

func (w *SupervisedWorker) daemon() *Daemon {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.d
}

// RunSupervisedWorker runs the worker over the channel the supervisor inherited
// into this process. It refuses to run without one, and does so before load
// reads or writes any local state.
func RunSupervisedWorker(ctx context.Context, getenv func(string) string, load func() (Config, error), logger *slog.Logger) error {
	w := NewSupervisedWorker(load, logger)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The daemon dying on its own ends the worker, so the supervisor sees it
	// lost instead of an active worker that claims nothing.
	var failed atomic.Pointer[error]
	w.onRunFailed = func(err error) {
		failed.Store(&err)
		cancel()
	}
	err := supervisor.RunWorker(ctx, getenv, w.Callbacks())
	if p := failed.Load(); p != nil {
		return fmt.Errorf("daemon stopped: %w", *p)
	}
	return err
}
