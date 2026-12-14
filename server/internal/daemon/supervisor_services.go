package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// SupervisorDataServices owns the durable outbox, environment manager and
// credential renewal for the lifetime of a supervisor profile lock.
type SupervisorDataServices struct {
	daemon       *Daemon
	reports      *supervisorReportService
	environments *supervisorEnvironmentService
	mu           sync.Mutex
	started      bool
}

// NewSupervisorDataServices constructs services without starting them. Pass
// Start and Handle to the supervisor configuration for the same profile.
func NewSupervisorDataServices(cfg Config, logger *slog.Logger) *SupervisorDataServices {
	d := New(cfg, logger)
	return &SupervisorDataServices{daemon: d, reports: &supervisorReportService{daemon: d}, environments: newSupervisorEnvironmentService(d.environments)}
}

// NewDataSupervisor binds the data services to the supervisor for one profile.
func NewDataSupervisor(cfg Config, supervisorCfg supervisor.Config, logger *slog.Logger) (*supervisor.Supervisor, error) {
	if cfg.Profile != supervisorCfg.Profile {
		return nil, errors.New("supervisor and data service profiles differ")
	}
	if supervisorCfg.StartServices != nil || supervisorCfg.ServiceHandler != nil {
		return nil, errors.New("supervisor data services already configured")
	}
	services := NewSupervisorDataServices(cfg, logger)
	supervisorCfg.StartServices = services.Start
	supervisorCfg.ServiceHandler = services.Handle
	supervisorCfg.ServiceGenerationDone = services.GenerationDone
	return supervisor.New(supervisorCfg)
}

// Start resolves and renews credentials before starting the singleton loops.
// The returned function cancels and joins them after the workers have exited.
func (s *SupervisorDataServices) Start(ctx context.Context) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil, errors.New("supervisor services already started")
	}
	if s.daemon.cfg.WorkerMode {
		return nil, errors.New("supervisor services cannot run in worker mode")
	}
	if s.daemon.terminalReports == nil || s.daemon.environments == nil {
		return nil, errors.New("supervisor services require a workspaces root")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.daemon.resolveAuth(); err != nil {
		return nil, err
	}
	s.daemon.tryRenewToken(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Restore manager and reported state before workers can issue requests.
	s.daemon.environments.load()
	serviceCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.environments.setContext(serviceCtx)
	var wg sync.WaitGroup
	for _, run := range []func(context.Context){s.daemon.terminalReportReplayLoop, s.daemon.environments.runLoaded, s.daemon.tokenRenewalLoop} {
		wg.Add(1)
		go func(run func(context.Context)) { defer wg.Done(); run(serviceCtx) }(run)
	}
	s.started = true
	var once sync.Once
	return func() { once.Do(func() { cancel(); wg.Wait(); s.environments.wg.Wait() }) }, nil
}

// Handle dispatches worker requests to the supervisor-owned services.
func (s *SupervisorDataServices) Handle(gen string, req supervisor.ServiceRequestPayload) supervisor.ServiceResponsePayload {
	switch req.Op {
	case supervisor.ServiceOpEnqueueReport:
		return s.reports.handle(gen, req)
	case supervisor.ServiceOpEnvironment:
		return s.environments.handle(gen, req)
	default:
		return supervisor.ServiceResponsePayload{RequestID: req.RequestID, Error: "unknown supervisor data service"}
	}
}

// GenerationDone releases state a worker generation held in the services.
func (s *SupervisorDataServices) GenerationDone(gen string) { s.environments.generationDone(gen) }
