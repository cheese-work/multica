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

// supervisedWorkerStopTimeout bounds how long a stop waits for the daemon's
// own shutdown (in-flight task cleanup) before reporting it unconfirmed.
const supervisedWorkerStopTimeout = 30 * time.Second

// SupervisedWorker adapts a Daemon to the supervisor's worker protocol so the
// handover transaction can start it, hand over to it and stop it.
//
// The phases map onto the protocol one to one:
//
//   - Prepare resolves credentials and binds the generation-private task
//     listener. It registers nothing and claims nothing.
//   - Activate, then the service client the supervisor attaches right after
//     the active acknowledgement, start the daemon. Claiming begins here and
//     never earlier, so an unused candidate stays inert.
//   - Quiesce and Resume pause and restore claiming without touching tasks.
//   - Shutdown stops the daemon. A quiesced worker is a drainer: its
//     successor owns the runtime registrations, so it leaves them online.
//
// Nothing in the default start path constructs a SupervisedWorker.
type SupervisedWorker struct {
	cfg    Config
	logger *slog.Logger

	// d is set by Prepare and read by the later callbacks, which the
	// supervisor protocol runs strictly after it.
	d *Daemon

	mu      sync.Mutex
	started bool
	runCtx  context.Context
	stopRun context.CancelFunc
	runDone chan struct{}

	// quiesced is true between a successful Quiesce and the Resume that undoes
	// it: the worker is a drainer and no longer owns the runtimes.
	quiesced atomic.Bool

	// onRunFailed reports an unexpected end of the daemon so the worker
	// process can exit and the supervisor sees it lost.
	onRunFailed func(error)
}

// NewSupervisedWorker returns an adapter for cfg. WorkerMode is forced on, and
// claiming is gated by the adapter, never by cfg.
func NewSupervisedWorker(cfg Config, logger *slog.Logger) *SupervisedWorker {
	cfg.WorkerMode = true
	cfg.StartPaused = false
	cfg.BudgetClient = nil
	ctx, cancel := context.WithCancel(context.Background())
	return &SupervisedWorker{cfg: cfg, logger: logger, runCtx: ctx, stopRun: cancel, runDone: make(chan struct{})}
}

// Callbacks returns the supervisor worker callbacks backed by w.
func (w *SupervisedWorker) Callbacks() supervisor.WorkerCallbacks {
	return supervisor.WorkerCallbacks{
		OnPrepared:      w.prepare,
		OnActivate:      w.activate,
		OnServiceClient: w.attach,
		OnQuiesce:       w.quiesce,
		OnResume:        w.resume,
		OnShutdown:      w.shutdown,
		OnParentDeath:   w.parentDeath,
	}
}

func (w *SupervisedWorker) prepare() (supervisor.PreparedInfo, error) {
	d := New(w.cfg, w.logger)
	if err := d.resolveAuth(); err != nil {
		return supervisor.PreparedInfo{}, err
	}
	addr, err := d.StartTaskListener()
	if err != nil {
		return supervisor.PreparedInfo{}, err
	}
	w.mu.Lock()
	w.d = d
	w.mu.Unlock()
	return supervisor.PreparedInfo{
		CLIVersion:     w.cfg.CLIVersion,
		CLICommit:      w.cfg.CLICommit,
		TaskListenAddr: addr,
		Ready:          true,
	}, nil
}

func (w *SupervisedWorker) activate(_ context.Context, _ uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.d == nil {
		return errors.New("supervised worker activated before it was prepared")
	}
	return nil
}

// attach receives the supervisor service client and starts the daemon on it.
// The client exists only once the worker is active, which is why starting the
// daemon waits for it: every claim goes through the supervisor's budget.
func (w *SupervisedWorker) attach(client *supervisor.ServiceClient) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.d == nil || w.started {
		return
	}
	w.started = true
	d := w.d
	d.cfg.BudgetClient = client
	d.attachOwnershipSignals()
	go func() {
		defer close(w.runDone)
		err := d.Run(w.runCtx)
		if err != nil && !errors.Is(err, context.Canceled) && w.runCtx.Err() == nil {
			w.logger.Error("supervised worker daemon stopped", "error", err)
			if w.onRunFailed != nil {
				w.onRunFailed(err)
			}
		}
	}()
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
	w.quiesced.Store(true)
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
	if err := d.Resume(ctx); err != nil {
		return err
	}
	w.quiesced.Store(false)
	return nil
}

func (w *SupervisedWorker) shutdown(ctx context.Context) error {
	d := w.daemon()
	if d == nil {
		w.stopRun()
		return nil
	}
	if w.quiesced.Load() {
		// A drainer must not deregister runtimes its successor now owns.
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

// RunSupervisedWorker runs cfg as a supervised worker over the channel the
// supervisor inherited into this process. It refuses to run without one.
func RunSupervisedWorker(ctx context.Context, getenv func(string) string, cfg Config, logger *slog.Logger) error {
	w := NewSupervisedWorker(cfg, logger)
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
