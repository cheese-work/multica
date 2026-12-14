package daemon

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

const flockSlotPollInterval = 25 * time.Millisecond

var (
	errExecSlotBusy        = errors.New("execution-slot: all slots are locked")
	errExecSlotUnavailable = errors.New("execution-slot: slot store unavailable")
)

// DaemonBudget coordinates execution slot reservations and DM reserve across
// overlapping worker generations (satisfied by *supervisor.ServiceClient).
type DaemonBudget interface {
	Reserve(ctx context.Context, wantSlots int) (supervisor.BudgetReservation, bool, error)
	CommitClaim(ctx context.Context, resID string, tasks []supervisor.BudgetTaskSpec) ([]string, error)
	Abandon(ctx context.Context, resID string) error
	ReserveLocal(ctx context.Context, taskID string, isNonDM bool) error
	ParkTask(ctx context.Context, taskID string) error
	ResumeTask(ctx context.Context, taskID string) error
	ReleaseTask(ctx context.Context, taskID string) error
}

type taskSlotPool struct {
	slots chan int // non-nil only in legacy in-memory mode

	flockDir    string
	expectedUID int
	cap         atomic.Int64
	wakeupMu    sync.Mutex
	waitCh      chan struct{}
}

func newInMemoryTaskSlotPool(maxConcurrentTasks int) *taskSlotPool {
	return newTaskSlotPoolFromChan(newTaskSlotSemaphore(maxConcurrentTasks))
}

func newTaskSlotPoolFromChan(sem chan int) *taskSlotPool {
	p := &taskSlotPool{
		slots:  sem,
		waitCh: make(chan struct{}),
	}
	p.cap.Store(int64(cap(sem)))
	return p
}

func newFlockTaskSlotPool(dir string, maxConcurrentTasks int) (*taskSlotPool, error) {
	uid := os.Geteuid()
	if err := ensureFlockExecSlotDir(dir, uid); err != nil {
		return nil, err
	}
	p := &taskSlotPool{
		flockDir:    dir,
		expectedUID: uid,
		waitCh:      make(chan struct{}),
	}
	p.cap.Store(int64(maxConcurrentTasks))
	return p, nil
}

func (p *taskSlotPool) isFlock() bool {
	return p != nil && p.flockDir != ""
}

func (p *taskSlotPool) Cap() int {
	if p == nil {
		return 0
	}
	return int(p.cap.Load())
}

func (p *taskSlotPool) SetCap(n int) {
	if p == nil || n < 0 {
		return
	}
	p.cap.Store(int64(n))
	p.broadcastRelease()
}

func (p *taskSlotPool) waitSignal() chan struct{} {
	p.wakeupMu.Lock()
	ch := p.waitCh
	p.wakeupMu.Unlock()
	return ch
}

func (p *taskSlotPool) broadcastRelease() {
	if p == nil {
		return
	}
	p.wakeupMu.Lock()
	if p.waitCh != nil {
		close(p.waitCh)
		p.waitCh = make(chan struct{})
	}
	p.wakeupMu.Unlock()
}

func (p *taskSlotPool) TryAcquire(ctx context.Context) (*taskSlotLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !p.isFlock() {
		select {
		case idx := <-p.slots:
			if err := ctx.Err(); err != nil {
				p.slots <- idx
				return nil, err
			}
			return newTaskSlotLeaseFromPool(p, idx, nil, nil), nil
		default:
			return nil, nil
		}
	}

	idx, f, err := acquireFlockExecutionSlot(p.flockDir, p.expectedUID, p.Cap())
	if err != nil {
		if errors.Is(err, errExecSlotBusy) {
			return nil, nil
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		closeFlockFile(f)
		p.broadcastRelease()
		return nil, err
	}
	return newTaskSlotLeaseFromPool(p, idx, f, nil), nil
}

func (p *taskSlotPool) WaitAcquire(ctx context.Context, wakeup <-chan struct{}, wait time.Duration) (lease *taskSlotLease, acquired, woke bool, err error) {
	lease, err = p.TryAcquire(ctx)
	if err != nil {
		return nil, false, false, err
	}
	if lease != nil {
		return lease, true, false, nil
	}
	if wait <= 0 {
		return nil, false, false, nil
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if p.isFlock() {
		ticker = time.NewTicker(flockSlotPollInterval)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	for {
		sig := p.waitSignal()
		select {
		case <-ctx.Done():
			return nil, false, false, ctx.Err()
		case <-wakeup:
			return nil, false, true, nil
		case <-timer.C:
			return nil, false, false, nil
		case <-sig:
		case <-tickCh:
		}
		lease, err = p.TryAcquire(ctx)
		if err != nil {
			return nil, false, false, err
		}
		if lease != nil {
			return lease, true, false, nil
		}
	}
}

func (p *taskSlotPool) DrainAvailable(ctx context.Context, maxExtra int) ([]*taskSlotLease, error) {
	if maxExtra <= 0 {
		return nil, nil
	}
	var out []*taskSlotLease
	for len(out) < maxExtra {
		lease, err := p.TryAcquire(ctx)
		if err != nil {
			releaseTaskSlotLeases(out)
			return nil, err
		}
		if lease == nil {
			return out, nil
		}
		out = append(out, lease)
	}
	return out, nil
}

func releaseTaskSlotLeases(leases []*taskSlotLease) {
	for _, l := range leases {
		if l != nil {
			l.release()
		}
	}
}

// taskSlotLease belongs to one task goroutine. A parked task keeps its task
// ownership but returns execution capacity, then may resume on a different index.
type taskSlotLease struct {
	mu     sync.Mutex
	pool   *taskSlotPool
	wakeup chan struct{}
	index  int
	file   *os.File
	held   bool

	budget DaemonBudget
	taskID string
}

func newTaskSlotLease(slots chan int, index int, wakeup chan struct{}) *taskSlotLease {
	return newTaskSlotLeaseFromPool(newTaskSlotPoolFromChan(slots), index, nil, wakeup)
}

func newTaskSlotLeaseFromPool(pool *taskSlotPool, index int, file *os.File, wakeup chan struct{}) *taskSlotLease {
	return &taskSlotLease{
		pool:   pool,
		wakeup: wakeup,
		index:  index,
		file:   file,
		held:   true,
	}
}

func (s *taskSlotLease) attachBudget(budget DaemonBudget, taskID string, wakeup chan struct{}) {
	s.mu.Lock()
	s.budget = budget
	s.taskID = taskID
	if wakeup != nil {
		s.wakeup = wakeup
	}
	s.mu.Unlock()
}

func (s *taskSlotLease) release() {
	s.mu.Lock()
	if !s.held {
		s.mu.Unlock()
		return
	}
	s.held = false
	pool := s.pool
	idx := s.index
	f := s.file
	s.file = nil
	wakeup := s.wakeup
	budget := s.budget
	taskID := s.taskID
	s.mu.Unlock()

	if f != nil {
		closeFlockFile(f)
		pool.broadcastRelease()
	} else if pool != nil && !pool.isFlock() {
		pool.slots <- idx
	}
	if budget != nil && taskID != "" {
		_ = budget.ParkTask(context.Background(), taskID)
	}
	signalPollerWakeup(wakeup)
}

func (s *taskSlotLease) acquire(ctx context.Context) error {
	if acquired, err := s.tryAcquire(ctx); acquired || err != nil {
		return err
	}

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	s.mu.Lock()
	pool := s.pool
	budget := s.budget
	s.mu.Unlock()

	if pool != nil && !pool.isFlock() && budget == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case index := <-pool.slots:
			return s.adopt(ctx, index, nil)
		}
	}

	ticker = time.NewTicker(flockSlotPollInterval)
	defer ticker.Stop()
	tickCh = ticker.C

	for {
		var sig chan struct{}
		if pool != nil {
			sig = pool.waitSignal()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sig:
		case <-tickCh:
		}
		if acquired, err := s.tryAcquire(ctx); acquired || err != nil {
			return err
		}
	}
}

func (s *taskSlotLease) tryAcquire(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.Lock()
	if s.held {
		s.mu.Unlock()
		return true, nil
	}
	pool := s.pool
	budget := s.budget
	taskID := s.taskID
	s.mu.Unlock()

	if budget != nil && taskID != "" {
		if err := budget.ResumeTask(ctx, taskID); err != nil {
			if errors.Is(err, supervisor.ErrBudgetExhausted) {
				return false, nil
			}
			return false, err
		}
	}

	acquiredLease, err := pool.TryAcquire(ctx)
	if err != nil {
		if budget != nil && taskID != "" {
			_ = budget.ParkTask(context.Background(), taskID)
		}
		return false, err
	}
	if acquiredLease == nil {
		if budget != nil && taskID != "" {
			_ = budget.ParkTask(context.Background(), taskID)
		}
		return false, nil
	}

	acquiredLease.mu.Lock()
	idx := acquiredLease.index
	f := acquiredLease.file
	acquiredLease.file = nil
	acquiredLease.held = false
	acquiredLease.mu.Unlock()

	if err := s.adopt(ctx, idx, f); err != nil {
		return false, err
	}
	return true, nil
}

type taskSlotLeaseContextKey struct{}

func withTaskSlotLease(ctx context.Context, slot *taskSlotLease) context.Context {
	if slot == nil {
		return ctx
	}
	return context.WithValue(ctx, taskSlotLeaseContextKey{}, slot)
}

func taskSlotLeaseFromContext(ctx context.Context) *taskSlotLease {
	if ctx == nil {
		return nil
	}
	slot, _ := ctx.Value(taskSlotLeaseContextKey{}).(*taskSlotLease)
	return slot
}

func (s *taskSlotLease) adopt(ctx context.Context, index int, file *os.File) error {
	s.mu.Lock()
	s.index = index
	s.file = file
	s.held = true
	s.mu.Unlock()

	// A ready token can win a select at the same time as cancellation.
	if err := ctx.Err(); err != nil {
		s.release()
		return err
	}
	return nil
}
