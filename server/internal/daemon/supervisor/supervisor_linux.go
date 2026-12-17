//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const defaultShutdownTimeout = 10 * time.Second

type State string

const (
	StateStarting State = "starting"
	StateActive   State = "active"
	StateQuiesced State = "quiesced"
	StateStopping State = "stopping"
	StateStopped  State = "stopped"
)

type Config struct {
	Profile      string
	StateDir     string
	WorkerBinary string
	// ResolveWorkerBinary returns the verifiable, non-symlink file a worker
	// reload should start, resolved at the time of the request. A reload runs
	// after the install changed, so a path captured at start may be gone or may
	// name the previous version; a stable install path (a symlink) is followed
	// here instead. Nil means WorkerBinary is the file to start.
	ResolveWorkerBinary func() (string, error)
	ExpectedHash        string
	WorkerArgs          []string
	WorkerEnv           []string
	HealthPort          int
	CLIVersion          string
	CLICommit           string
	PrepareTimeout      time.Duration
	ShutdownTimeout     time.Duration
	MaxConcurrentTasks  int
	ReservedChatSlots   int
	MemoryBudget        int64
	RDefault            int64
	ServiceHandler      func(string, ServiceRequestPayload) ServiceResponsePayload
	// StartServices starts profile-owned services while the profile lock is held.
	// Its stop function must wait for the services to finish.
	StartServices func(context.Context) (func(), error)
	// ServiceGenerationDone runs after a worker generation's service socket
	// closes, so profile-owned services can release state it held.
	ServiceGenerationDone func(genID string)

	// AttemptTimeout is the single budget Quiesce and Activate share for one
	// handover attempt. Zero means 4 seconds.
	AttemptTimeout time.Duration
	// DrainStallAfter is when a drainer is reported as stalled. It is never
	// killed for it. Zero means 30 minutes.
	DrainStallAfter time.Duration
	// LogPath receives every worker's stdout and stderr, one tagged line each.
	// Empty discards worker output.
	LogPath string
	// LogMaxMegabytes, LogMaxBackups and LogMaxLineBytes bound LogPath. Zero
	// means 50 MB, 3 backups and 16 KiB.
	LogMaxMegabytes int
	LogMaxBackups   int
	LogMaxLineBytes int

	// OnExit runs once at the end of Run with its result, after every worker
	// generation has been stopped and while the profile lock is still held. A
	// host uses it to record a final shutdown outcome that a waiting stop reads
	// the moment the lock is released.
	OnExit func(runErr error)
}

type WorkerInfo struct {
	GenerationID   string          `json:"generation_id"`
	Role           string          `json:"role"`
	Epoch          uint64          `json:"epoch"`
	Process        ProcessIdentity `json:"process"`
	BinaryDigest   string          `json:"binary_digest"`
	TaskListenAddr string          `json:"task_listen_addr,omitempty"`
	CLIVersion     string          `json:"cli_version,omitempty"`
	CLICommit      string          `json:"cli_commit,omitempty"`
}

type Snapshot struct {
	State        State       `json:"state"`
	HealthPort   int         `json:"health_port"`
	Epoch        uint64      `json:"epoch"`
	ActiveWorker *WorkerInfo `json:"active_worker,omitempty"`
	// Candidate is the unused worker being prepared or activated.
	Candidate *WorkerInfo `json:"candidate,omitempty"`
	// Drainer is the previous active worker finishing its tasks.
	Drainer *WorkerInfo `json:"drainer,omitempty"`
	// PendingTarget is the latest requested target not yet started.
	PendingTarget *Target `json:"pending_target,omitempty"`
	// Maintenance is true while a maintenance hold blocks activation.
	Maintenance bool `json:"maintenance,omitempty"`
	// Handovers lists settled attempts, oldest first.
	Handovers []HandoverReceipt `json:"handovers,omitempty"`
	// DrainStalled is true once a drainer outlives Config.DrainStallAfter. The
	// drainer is never killed for it.
	DrainStalled bool `json:"drain_stalled,omitempty"`
}

type controlOp int

const (
	controlOpQuiesce controlOp = iota + 1
	controlOpResume
)

type controlRequest struct {
	op     controlOp
	ctx    context.Context
	reason string
	resp   chan controlResponse
}

type controlResponse struct {
	quiesced QuiescedPayload
	err      error
}

type workerSession struct {
	sock          *os.File
	process       *os.Process
	waitCh        <-chan error
	genID         string
	writeMu       sync.Mutex
	outSeq        uint64
	inSeq         uint64
	readerStarted bool
	ctrlReplyCh   chan Envelope
	readErr       error
	// epoch is the latest control epoch granted to this worker; it stamps
	// every message sent to it.
	epoch atomic.Uint64
}

// sessEpoch is the epoch to stamp on a message to sess.
func (s *Supervisor) sessEpoch(sess *workerSession) uint64 {
	if e := sess.epoch.Load(); e > 0 {
		return e
	}
	return s.epochs.Current()
}

func (ws *workerSession) sendEnvelope(msgType MessageType, epoch uint64, payload any) error {
	ws.writeMu.Lock()
	defer ws.writeMu.Unlock()
	ws.outSeq++
	env, err := NewEnvelope(msgType, ws.genID, epoch, ws.outSeq, payload)
	if err != nil {
		return err
	}
	return WriteEnvelope(ws.sock, env)
}

type Supervisor struct {
	cfg       Config
	epochs    EpochTracker
	budget    *AdmissionBudget
	ownership *OwnershipRegistry
	mu        sync.RWMutex
	state     State
	port      int
	active    *WorkerInfo
	startAt   time.Time
	controlCh chan controlRequest

	// Handover state, guarded by mu.
	candidate *WorkerInfo
	drainer   *WorkerInfo
	pending   *pendingTarget
	// inflightDigest is the digest of the target whose handover is running.
	inflightDigest string
	maintenance    bool
	drainStalled   bool
	receipts       []HandoverReceipt
	nextAttempt    uint64
	kick           chan struct{}
	sink           *logSink
	stopRun        context.CancelFunc
}

func New(cfg Config) (*Supervisor, error) {
	if cfg.StateDir == "" {
		return nil, errors.New("supervisor state directory is required")
	}
	if cfg.WorkerBinary == "" {
		return nil, errors.New("worker binary path is required")
	}
	if cfg.PrepareTimeout <= 0 {
		cfg.PrepareTimeout = 60 * time.Second
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = defaultShutdownTimeout
	}
	var budget *AdmissionBudget
	if cfg.MaxConcurrentTasks > 0 {
		budget = NewAdmissionBudget(BudgetConfig{
			MaxConcurrentTasks: cfg.MaxConcurrentTasks,
			ReservedChatSlots:  cfg.ReservedChatSlots,
			MemoryBudget:       cfg.MemoryBudget,
			RDefault:           cfg.RDefault,
		})
	}
	return &Supervisor{
		cfg:       cfg,
		budget:    budget,
		ownership: NewOwnershipRegistry(),
		state:     StateStarting,
		controlCh: make(chan controlRequest),
		kick:      make(chan struct{}, 1),
	}, nil
}

func (s *Supervisor) Budget() *AdmissionBudget {
	return s.budget
}

// Ownership returns the registry of connected worker generations.
func (s *Supervisor) Ownership() *OwnershipRegistry {
	return s.ownership
}

func (s *Supervisor) SetMaxConcurrentTasks(n int) error {
	return s.budget.SetMaxConcurrentTasks(n)
}

func (s *Supervisor) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var workerCopy *WorkerInfo
	if s.active != nil {
		cp := *s.active
		workerCopy = &cp
	}
	snap := Snapshot{
		State:        s.state,
		HealthPort:   s.port,
		Epoch:        s.epochs.Current(),
		ActiveWorker: workerCopy,
		Maintenance:  s.maintenance,
		DrainStalled: s.drainStalled,
		Handovers:    append([]HandoverReceipt(nil), s.receipts...),
	}
	if s.candidate != nil {
		cp := *s.candidate
		snap.Candidate = &cp
	}
	if s.drainer != nil {
		cp := *s.drainer
		snap.Drainer = &cp
	}
	if s.pending != nil {
		cp := s.pending.target
		snap.PendingTarget = &cp
	}
	return snap
}

func (s *Supervisor) setState(st State) {
	s.mu.Lock()
	s.state = st
	s.mu.Unlock()
}

// Run starts the dormant supervisor skeleton: acquires the profile lock,
// binds the fixed health listener, writes PID and port records owned by
// the supervisor PID, launches and validates one active worker over an
// inherited socketpair, and cleanly shuts down the worker before releasing
// the profile lock.
func (s *Supervisor) Run(ctx context.Context) (runErr error) {
	ctx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	s.mu.Lock()
	s.stopRun = stopRun
	s.mu.Unlock()
	if err := os.MkdirAll(s.cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create supervisor state dir: %w", err)
	}
	lockPath := filepath.Join(s.cfg.StateDir, "daemon.lock")
	lockFile, err := acquireExclusiveLock(lockPath)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	// Registered after the lock release so it runs first: the outcome is
	// final before any waiter can take the lock.
	defer func() {
		if s.cfg.OnExit != nil {
			s.cfg.OnExit(runErr)
		}
	}()
	if s.cfg.StartServices != nil {
		stop, err := s.cfg.StartServices(ctx)
		if err != nil {
			return fmt.Errorf("start supervisor services: %w", err)
		}
		if stop == nil {
			return errors.New("start supervisor services: missing stop function")
		}
		defer stop()
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.cfg.HealthPort))
	if err != nil {
		return fmt.Errorf("bind supervisor health port: %w", err)
	}
	defer ln.Close()
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("unexpected health listener address %T", ln.Addr())
	}
	actualPort := tcpAddr.Port

	supPID := os.Getpid()
	pidPath := filepath.Join(s.cfg.StateDir, "daemon.pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(supPID)), 0o644); err != nil {
		return fmt.Errorf("write supervisor pid file: %w", err)
	}
	defer removeFileIfPIDMatches(pidPath, supPID)

	portPath := filepath.Join(s.cfg.StateDir, "daemon.port")
	if err := writePortRecordAtomic(portPath, actualPort, supPID); err != nil {
		return fmt.Errorf("write supervisor port record: %w", err)
	}
	defer removePortRecordIfPIDMatches(portPath, supPID)

	s.mu.Lock()
	s.port = actualPort
	s.startAt = time.Now()
	s.mu.Unlock()

	srvCtx, srvCancel := context.WithCancel(ctx)
	defer srvCancel()
	srv := &http.Server{Handler: s.healthMux()}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.Serve(ln)
	}()
	// Shutdown, not Close: a reply already being written (the /shutdown
	// answer) finishes before its connection closes.
	srvClosed := make(chan struct{})
	go func() {
		defer close(srvClosed)
		<-srvCtx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(sctx) != nil {
			_ = srv.Close()
		}
	}()
	defer func() {
		srvCancel()
		<-srvDone
		<-srvClosed
	}()

	supID, err := CurrentProcessIdentity()
	if err != nil {
		return fmt.Errorf("read supervisor process identity: %w", err)
	}
	sink, err := s.openLogSink()
	if err != nil {
		return err
	}
	defer sink.Close()
	s.sink = sink

	first, err := s.startWorker(ctx, Target{WorkerBinary: s.cfg.WorkerBinary, ExpectedHash: s.cfg.ExpectedHash}, supID, RoleActive)
	if err != nil {
		return err
	}
	const firstEpoch uint64 = 1
	if err := s.epochs.ValidateGrant(firstEpoch); err != nil {
		s.reapUnused(first)
		return err
	}
	if err := s.activateWorker(ctx, first, firstEpoch, time.Now().Add(s.cfg.PrepareTimeout)); err != nil {
		s.reapUnused(first)
		return err
	}
	s.setActive(first)
	return s.runLoop(ctx, first)
}

// Stop asks Run to stop every worker generation and return. It returns at
// once and is safe to call before, during or after Run.
func (s *Supervisor) Stop() {
	s.mu.RLock()
	stop := s.stopRun
	s.mu.RUnlock()
	if stop != nil {
		stop()
	}
}

func (s *Supervisor) Quiesce(ctx context.Context, reason string) (QuiescedPayload, error) {
	if s.controlCh == nil {
		return QuiescedPayload{}, errors.New("supervisor not initialized")
	}
	req := controlRequest{
		op:     controlOpQuiesce,
		ctx:    ctx,
		reason: reason,
		resp:   make(chan controlResponse, 1),
	}
	select {
	case s.controlCh <- req:
	case <-ctx.Done():
		return QuiescedPayload{}, ctx.Err()
	}
	select {
	case resp := <-req.resp:
		return resp.quiesced, resp.err
	case <-ctx.Done():
		return QuiescedPayload{}, ctx.Err()
	}
}

func (s *Supervisor) Resume(ctx context.Context) error {
	if s.controlCh == nil {
		return errors.New("supervisor not initialized")
	}
	req := controlRequest{
		op:   controlOpResume,
		ctx:  ctx,
		resp: make(chan controlResponse, 1),
	}
	select {
	case s.controlCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case resp := <-req.resp:
		return resp.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Supervisor) startSessionReader(sess *workerSession) error {
	if err := s.ownership.Open(sess.genID, s.signalDelivery(sess, s.epochs.Current)); err != nil {
		return err
	}
	sess.readerStarted = true
	sess.ctrlReplyCh = make(chan Envelope, 4)
	// A worker's own messages carry the epoch it was first activated under;
	// a later epoch granted to it only raises what the supervisor sends.
	floor := s.sessEpoch(sess)
	go func() {
		// Drain queued replies before reporting EOF, including the final cleanup ACK.
		defer close(sess.ctrlReplyCh)
		for {
			env, err := ReadEnvelope(sess.sock)
			if err != nil {
				sess.readErr = err
				return
			}
			epoch := s.sessEpoch(sess)
			if err := env.Validate(sess.genID, floor, sess.inSeq); err != nil {
				sess.readErr = err
				return
			}
			sess.inSeq = env.Seq
			if env.Type == MsgServiceRequest {
				var req ServiceRequestPayload
				if uerr := json.Unmarshal(env.Payload, &req); uerr != nil {
					resp := ServiceResponsePayload{Error: uerr.Error()}
					_ = sess.sendEnvelope(MsgServiceResponse, epoch, resp)
					continue
				}
				resp := s.handleServiceRequest(sess.genID, req)
				_ = sess.sendEnvelope(MsgServiceResponse, epoch, resp)
				continue
			}
			sess.ctrlReplyCh <- env
		}
	}()
	return nil
}

// ServeWorkerBudget serves MsgServiceRequest calls for one worker generation
// over sock and releases that generation's budget entries when the socket closes.
func (s *Supervisor) ServeWorkerBudget(ctx context.Context, genID string, epoch uint64, sock *os.File) error {
	return s.ServeWorkerBudgetUntilGone(ctx, genID, epoch, sock, nil)
}

// ServeWorkerBudgetUntilGone is ServeWorkerBudget for a worker whose process
// the caller can observe: gone closes when that process has exited. A cleanup
// lease the generation holds is kept after the socket closes until then, so a
// worker that lost its channel mid-deletion still excludes every peer. A nil
// gone releases the lease with the socket.
func (s *Supervisor) ServeWorkerBudgetUntilGone(ctx context.Context, genID string, epoch uint64, sock *os.File, gone <-chan struct{}) error {
	defer s.releaseGeneration(genID, gone)
	sess := &workerSession{sock: sock, genID: genID}
	if err := s.ownership.Open(genID, s.signalDelivery(sess, func() uint64 { return epoch })); err != nil {
		return err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			shutdownSocket(sock)
			_ = sock.SetReadDeadline(time.Now())
		case <-done:
		}
	}()
	for {
		env, err := ReadEnvelope(sock)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := env.Validate(genID, epoch, sess.inSeq); err != nil {
			return err
		}
		sess.inSeq = env.Seq
		if env.Type != MsgServiceRequest {
			continue
		}
		var req ServiceRequestPayload
		if uerr := json.Unmarshal(env.Payload, &req); uerr != nil {
			_ = sess.sendEnvelope(MsgServiceResponse, epoch, ServiceResponsePayload{Error: uerr.Error()})
			continue
		}
		resp := s.handleServiceRequest(genID, req)
		if werr := sess.sendEnvelope(MsgServiceResponse, epoch, resp); werr != nil {
			return werr
		}
	}
}

// releaseGeneration forgets a generation. A cleanup lease it held outlives
// its channel until gone closes, because the worker process may still be
// deleting shared state. A nil gone means the worker ends with its channel.
func (s *Supervisor) releaseGeneration(genID string, gone <-chan struct{}) {
	s.ownership.CloseUntilGone(genID, gone)
	s.budget.ReleaseGeneration(genID)
	if s.cfg.ServiceGenerationDone != nil {
		s.cfg.ServiceGenerationDone(genID)
	}
}

// signalDelivery pushes a control signal to one worker session.
func (s *Supervisor) signalDelivery(sess *workerSession, epoch func() uint64) func(ControlSignal) error {
	return func(sig ControlSignal) error {
		return sess.sendEnvelope(MsgControlSignal, epoch(), sig)
	}
}

func (s *Supervisor) handleOwnershipRequest(genID string, req ServiceRequestPayload) ServiceResponsePayload {
	resp := ServiceResponsePayload{RequestID: req.RequestID}
	switch req.Op {
	case ServiceOpOwnershipPublish:
		var facts OwnershipFacts
		if err := json.Unmarshal(req.Data, &facts); err != nil {
			resp.Error = err.Error()
			return resp
		}
		if err := s.ownership.Publish(genID, facts); err != nil {
			resp.Error = err.Error()
			return resp
		}
	case ServiceOpOwnershipUnion:
		data, err := json.Marshal(s.ownership.Union(s.budget, genID))
		if err != nil {
			resp.Error = err.Error()
			return resp
		}
		resp.Data = data
	case ServiceOpCleanupAcquire:
		granted, reason := s.ownership.AcquireCleanup(s.budget, genID)
		data, err := json.Marshal(CleanupGrant{Granted: granted, Reason: reason})
		if err != nil {
			resp.Error = err.Error()
			return resp
		}
		resp.Data = data
	case ServiceOpCleanupRelease:
		s.ownership.ReleaseCleanup(genID)
	case ServiceOpRouteSignal:
		var sig ControlSignal
		if err := json.Unmarshal(req.Data, &sig); err != nil || sig.TaskID == "" {
			resp.Error = "invalid control signal"
			return resp
		}
		data, err := json.Marshal(s.ownership.Route(s.budget, genID, sig))
		if err != nil {
			resp.Error = err.Error()
			return resp
		}
		resp.Data = data
	}
	resp.OK = true
	return resp
}

func (s *Supervisor) handleHandoverRequest(genID string, req ServiceRequestPayload) ServiceResponsePayload {
	resp := ServiceResponsePayload{RequestID: req.RequestID}
	res, err := s.requestReload(genID)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	data, err := json.Marshal(res)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	resp.Data = data
	resp.OK = true
	return resp
}

func (s *Supervisor) handleServiceRequest(genID string, req ServiceRequestPayload) ServiceResponsePayload {
	switch req.Op {
	case ServiceOpOwnershipPublish, ServiceOpOwnershipUnion, ServiceOpRouteSignal, ServiceOpCleanupAcquire, ServiceOpCleanupRelease:
		return s.handleOwnershipRequest(genID, req)
	case ServiceOpRequestHandover:
		return s.handleHandoverRequest(genID, req)
	}
	if (req.Op == ServiceOpEnqueueReport || req.Op == ServiceOpEnvironment) && s.cfg.ServiceHandler != nil {
		return s.cfg.ServiceHandler(genID, req)
	}
	if s.budget == nil {
		return ServiceResponsePayload{RequestID: req.RequestID, Error: "service unavailable"}
	}
	return s.budget.HandleServiceRequest(genID, req)
}

func (s *Supervisor) readControlReply(ctx context.Context, sess *workerSession, timeout time.Duration) (Envelope, error) {
	if !sess.readerStarted {
		_ = sess.sock.SetReadDeadline(time.Now().Add(timeout))
		readDone := make(chan struct{})
		defer close(readDone)
		go func() {
			select {
			case <-ctx.Done():
				_ = sess.sock.SetReadDeadline(time.Now())
			case <-readDone:
			}
		}()
		reply, err := ReadEnvelope(sess.sock)
		_ = sess.sock.SetReadDeadline(time.Time{})
		if err != nil {
			return Envelope{}, err
		}
		if err := reply.Validate(sess.genID, s.sessEpoch(sess), sess.inSeq); err != nil {
			return Envelope{}, err
		}
		sess.inSeq = reply.Seq
		return reply, nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case reply, ok := <-sess.ctrlReplyCh:
		if ok {
			return reply, nil
		}
		if sess.readErr != nil {
			return Envelope{}, sess.readErr
		}
		return Envelope{}, io.EOF
	case <-timer.C:
		return Envelope{}, os.ErrDeadlineExceeded
	case <-ctx.Done():
		return Envelope{}, ctx.Err()
	}
}

func (s *Supervisor) quiesceWorker(ctx context.Context, sess *workerSession, reason string) (QuiescedPayload, error) {
	if s.Snapshot().State != StateActive {
		return QuiescedPayload{}, fmt.Errorf("cannot quiesce worker in state %s", s.Snapshot().State)
	}
	epoch := s.sessEpoch(sess)
	if err := sess.sendEnvelope(MsgQuiesce, epoch, QuiescePayload{Reason: reason}); err != nil {
		return QuiescedPayload{}, fmt.Errorf("send quiesce: %w", err)
	}

	timeout := s.cfg.PrepareTimeout
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		if d := time.Until(deadline); d > 0 {
			timeout = d
		} else {
			timeout = time.Millisecond
		}
	}
	reply, err := s.readControlReply(ctx, sess, timeout)
	if err != nil {
		return QuiescedPayload{}, fmt.Errorf("read quiesced: %w", err)
	}
	if reply.Type == MsgError {
		var errPayload ErrorPayload
		_ = json.Unmarshal(reply.Payload, &errPayload)
		return QuiescedPayload{}, fmt.Errorf("worker quiesce failed: %s", errPayload.Message)
	}
	if reply.Type != MsgQuiesced {
		return QuiescedPayload{}, fmt.Errorf("%w: expected %s, got %s", ErrInvalidEnvelope, MsgQuiesced, reply.Type)
	}
	var payload QuiescedPayload
	if err := json.Unmarshal(reply.Payload, &payload); err != nil {
		return QuiescedPayload{}, fmt.Errorf("%w: decode quiesced payload: %w", ErrInvalidEnvelope, err)
	}
	if !payload.Settled {
		return QuiescedPayload{}, errors.New("worker reported unsettled quiesce")
	}
	return payload, nil
}

func (s *Supervisor) resumeWorker(ctx context.Context, sess *workerSession) error {
	if s.Snapshot().State != StateQuiesced {
		return fmt.Errorf("cannot resume worker in state %s", s.Snapshot().State)
	}
	epoch := s.sessEpoch(sess)
	if err := sess.sendEnvelope(MsgResume, epoch, ResumePayload{Epoch: epoch}); err != nil {
		return fmt.Errorf("send resume: %w", err)
	}

	timeout := s.cfg.PrepareTimeout
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		if d := time.Until(deadline); d > 0 {
			timeout = d
		} else {
			timeout = time.Millisecond
		}
	}
	reply, err := s.readControlReply(ctx, sess, timeout)
	if err != nil {
		return fmt.Errorf("read resume active ack: %w", err)
	}
	if reply.Type == MsgError {
		var errPayload ErrorPayload
		_ = json.Unmarshal(reply.Payload, &errPayload)
		return fmt.Errorf("worker resume failed: %s", errPayload.Message)
	}
	if reply.Type != MsgActiveAck {
		return fmt.Errorf("%w: expected %s, got %s", ErrInvalidEnvelope, MsgActiveAck, reply.Type)
	}
	return nil
}

func (s *Supervisor) requestCleanup(sess *workerSession) error {
	if err := sess.sendEnvelope(MsgShutdown, s.sessEpoch(sess), ShutdownPayload{Reason: "supervisor_shutdown"}); err != nil {
		return err
	}
	ack, err := s.readControlReply(context.Background(), sess, s.cfg.ShutdownTimeout)
	if err != nil {
		return fmt.Errorf("read cleanup acknowledgement: %w", err)
	}
	if ack.Type != MsgCleanupAck {
		return fmt.Errorf("unexpected shutdown response %q", ack.Type)
	}
	var payload CleanupAckPayload
	if err := json.Unmarshal(ack.Payload, &payload); err != nil {
		return fmt.Errorf("invalid cleanup acknowledgement: %w", err)
	}
	if !payload.CleanupConfirmed {
		return fmt.Errorf("worker cleanup unconfirmed: %s", payload.Error)
	}
	return nil
}

func (s *Supervisor) shutdownWorker(sess *workerSession) error {
	// A process exit alone cannot confirm cleanup of its task trees. The ACK
	// and the exit may arrive in either order. Give both the same deadline.
	timer := time.NewTimer(s.cfg.ShutdownTimeout)
	defer timer.Stop()
	ackErr := s.requestCleanup(sess)
	select {
	case waitErr := <-sess.waitCh:
		return errors.Join(waitErr, ackErr)
	case <-timer.C:
	}

	_ = sess.process.Signal(syscall.SIGTERM)
	select {
	case <-sess.waitCh:
		return errors.New("worker required SIGTERM during shutdown")
	case <-time.After(2 * time.Second):
	}
	_ = sess.process.Kill()
	<-sess.waitCh
	return errors.New("worker required SIGKILL during shutdown")
}

// taskTotals reports the single-process daemon's task counters for every
// generation together, active worker and drainers alike:
//
//   - active_task_count: every claimed task, parked or not, from the admission
//     budget that charges each task to its generation.
//   - resource_wait_task_count: tasks parked behind a directory lock.
//   - running_task_count: live provider sessions, summed from the count each
//     worker reports with its ownership facts.
//
// The budget numbers come from one snapshot that also holds the claims in
// flight, so a claim that settles while sampling shows as a claim or as a task,
// never as neither. The totals are complete only when every open generation
// has published complete facts and its running count, and no claim is in
// flight. Otherwise a task may exist that the sample does not show: the active
// count is reported as at least one, never as no work, and the wait and
// running counts are null.
func (s *Supervisor) taskTotals() map[string]any {
	out := map[string]any{"running_task_count": nil}
	if s.budget == nil {
		out["active_task_count"] = 1
		out["resource_wait_task_count"] = nil
		out["task_totals_complete"] = false
		return out
	}
	b := s.budget.Snapshot()
	factsComplete, runningKnown, running := s.ownership.RunningTotals()
	complete := factsComplete && runningKnown && b.Reservations == 0
	active := b.ActiveTotal
	out["task_totals_complete"] = complete
	if complete {
		out["resource_wait_task_count"] = b.ActiveTotal - b.ActiveNonParked
		out["running_task_count"] = running
	} else {
		out["resource_wait_task_count"] = nil
		active = max(active, 1)
	}
	out["active_task_count"] = active
	out["reserved_chat_slots"] = b.ReservedChatSlots
	// Same rule as the daemon: chat runs are the tasks that are not issue runs.
	out["reserved_chat_slots_free"] = max(0, b.ReservedChatSlots-(b.ActiveTotal-b.ActiveNonDM))
	return out
}

func (s *Supervisor) healthMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		snap := s.Snapshot()
		status := "starting"
		if snap.State == StateActive {
			status = "running"
		}
		resp := map[string]any{
			"status":          status,
			"pid":             os.Getpid(),
			"os":              runtime.GOOS,
			"uptime":          time.Since(s.startAt).Truncate(time.Second).String(),
			"profile":         s.cfg.Profile,
			"cli_version":     s.cfg.CLIVersion,
			"cli_commit":      s.cfg.CLICommit,
			"supervisor_mode": true,
			"control_epoch":   snap.Epoch,
		}
		if snap.ActiveWorker != nil {
			resp["active_generation"] = snap.ActiveWorker.GenerationID
			resp["worker_pid"] = snap.ActiveWorker.Process.PID
		}
		if snap.Drainer != nil {
			resp["drainer_generation"] = snap.Drainer.GenerationID
			resp["drain_stalled"] = snap.DrainStalled
		}
		// Additive: one entry per worker generation, so a status reader sees
		// the candidate and the drainer as well as the active worker.
		gens := make([]WorkerInfo, 0, 3)
		for _, g := range []*WorkerInfo{snap.ActiveWorker, snap.Candidate, snap.Drainer} {
			if g != nil {
				gens = append(gens, *g)
			}
		}
		resp["generations"] = gens
		resp["generation_count"] = len(gens)
		for k, v := range s.taskTotals() {
			resp[k] = v
		}
		if snap.Maintenance {
			resp["maintenance_held"] = true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	// Same contract as the single-process daemon: POST stops it, and the reply
	// flushes before the stop starts. The listener is loopback only.
	mux.HandleFunc("/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "shutting down"})
		// The reply must be on the wire before the stop closes the listener.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		s.Stop()
	})
	return mux
}

type WorkerCallbacks struct {
	OnPrepared      func() (PreparedInfo, error)
	OnServiceClient func(client *ServiceClient)
	OnActivate      func(ctx context.Context, epoch uint64) error
	OnQuiesce       func(ctx context.Context) (QuiescedPayload, error)
	OnResume        func(ctx context.Context, epoch uint64) error
	OnShutdown      func(ctx context.Context) error
	// OnRetire runs when the supervisor commits a successor. The worker is a
	// drainer from then on. It is sent after the commit, so a worker that is
	// rolled back or stopped without a successor never receives it.
	OnRetire      func()
	OnParentDeath func()
}

// RunWorker executes the worker side of the Slice 1 supervisor socketpair
// handshake and parent-death monitoring. It refuses direct invocation without
// an inherited supervisor channel.
func RunWorker(ctx context.Context, getenv func(string) string, cb WorkerCallbacks) error {
	conn, genID, supervisorPID, err := AdoptWorkerChannel(getenv)
	if err != nil {
		return err
	}
	defer conn.Close()

	// A service manager can signal the whole control group. While the
	// supervisor is alive, let its Shutdown request drive cleanup and the ACK.
	// Parent loss is detected by the socket and the parent PID check below.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve worker executable: %w", err)
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("resolve worker executable symlink: %w", err)
	}
	buildID, err := VerifyBinaryFile(exePath, "")
	if err != nil {
		return fmt.Errorf("verify worker build identity: %w", err)
	}
	selfID, err := CurrentProcessIdentity()
	if err != nil {
		return fmt.Errorf("read worker process identity: %w", err)
	}

	var prepInfo PreparedInfo
	if cb.OnPrepared != nil {
		prepInfo, err = cb.OnPrepared()
		if err != nil {
			return err
		}
	} else {
		prepInfo.Ready = true
	}

	var outSeq uint64 = 1
	var inSeq uint64
	var writeMu sync.Mutex
	var epochs EpochTracker

	sendWorkerEnvelope := func(msgType MessageType, epoch uint64, payload any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		outSeq++
		env, merr := NewEnvelope(msgType, genID, epoch, outSeq, payload)
		if merr != nil {
			return merr
		}
		return WriteEnvelope(conn, env)
	}

	svcClient := newAttachedServiceClient(conn, genID, epochs.Current, &writeMu, &outSeq)
	defer svcClient.closeAttached()

	prepEnv, err := NewEnvelope(MsgPrepared, genID, 0, outSeq, PreparedPayload{
		Worker:         selfID,
		BinaryDigest:   buildID.Digest,
		CLIVersion:     prepInfo.CLIVersion,
		CLICommit:      prepInfo.CLICommit,
		TaskListenAddr: prepInfo.TaskListenAddr,
		Ready:          prepInfo.Ready,
	})
	if err != nil {
		return err
	}
	if err := WriteEnvelope(conn, prepEnv); err != nil {
		return fmt.Errorf("send prepared: %w", err)
	}

	actEnv, err := ReadEnvelope(conn)
	if err != nil {
		return fmt.Errorf("read activate: %w", err)
	}
	if err := actEnv.Validate(genID, 1, inSeq); err != nil {
		return err
	}
	if actEnv.Type != MsgActivate {
		return fmt.Errorf("%w: expected %s, got %s", ErrInvalidEnvelope, MsgActivate, actEnv.Type)
	}
	if err := epochs.ValidateGrant(actEnv.Epoch); err != nil {
		return err
	}
	inSeq = actEnv.Seq
	if cb.OnActivate != nil {
		if err := cb.OnActivate(ctx, epochs.Current()); err != nil {
			return err
		}
	}

	if err := sendWorkerEnvelope(MsgActiveAck, epochs.Current(), ActiveAckPayload{Epoch: epochs.Current()}); err != nil {
		return fmt.Errorf("send active ack: %w", err)
	}
	type readResult struct {
		env     Envelope
		err     error
		invalid bool
	}
	msgCh := make(chan readResult, 1)
	go func() {
		for {
			env, rerr := ReadEnvelope(conn)
			if rerr != nil {
				msgCh <- readResult{err: rerr}
				return
			}
			// Validate sequence/epoch and dispatch service responses directly in the
			// reader goroutine so budget RPCs cannot deadlock while OnQuiesce blocks
			// the control loop.
			if verr := env.Validate(genID, epochs.Current(), inSeq); verr != nil {
				msgCh <- readResult{err: verr, invalid: true}
				return
			}
			inSeq = env.Seq
			if env.Type == MsgServiceResponse {
				_ = svcClient.deliverEnvelope(env)
				continue
			}
			if env.Type == MsgControlSignal {
				svcClient.deliverSignal(env)
				continue
			}
			msgCh <- readResult{env: env}
		}
	}()

	// The reader above runs before the callback, so a worker may call the
	// supervisor from it and get the reply.
	if cb.OnServiceClient != nil {
		cb.OnServiceClient(svcClient)
	}

	var parentDeathOnce sync.Once
	notifyParentDeath := func() {
		parentDeathOnce.Do(func() {
			if cb.OnParentDeath != nil {
				cb.OnParentDeath()
			}
		})
	}

	var shutdownDeadline <-chan time.Time
	ppidTicker := time.NewTicker(100 * time.Millisecond)
	defer ppidTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			notifyParentDeath()
			return ErrSupervisorLost
		case <-signals:
			// Bound the wait if the supervisor is alive but unresponsive.
			if shutdownDeadline == nil {
				shutdownDeadline = time.After(defaultShutdownTimeout)
			}
		case <-shutdownDeadline:
			notifyParentDeath()
			return ErrSupervisorLost
		case <-ppidTicker.C:
			if os.Getppid() != supervisorPID {
				notifyParentDeath()
				return ErrSupervisorLost
			}
		case res := <-msgCh:
			if res.err != nil {
				if res.invalid {
					return res.err
				}
				if errors.Is(res.err, io.EOF) || errors.Is(res.err, io.ErrUnexpectedEOF) {
					notifyParentDeath()
					return ErrSupervisorLost
				}
				notifyParentDeath()
				return fmt.Errorf("%w: %w", ErrSupervisorLost, res.err)
			}
			switch res.env.Type {
			case MsgQuiesce:
				var qPayload QuiescedPayload
				var qErr error
				if cb.OnQuiesce != nil {
					qPayload, qErr = cb.OnQuiesce(ctx)
				} else {
					qPayload = QuiescedPayload{
						Epoch:          epochs.Current(),
						TaskListenAddr: prepInfo.TaskListenAddr,
						Settled:        true,
					}
				}
				if qErr != nil {
					_ = sendWorkerEnvelope(MsgError, epochs.Current(), ErrorPayload{Message: qErr.Error()})
					continue
				}
				qPayload.Epoch = epochs.Current()
				if qPayload.TaskListenAddr == "" {
					qPayload.TaskListenAddr = prepInfo.TaskListenAddr
				}
				if merr := sendWorkerEnvelope(MsgQuiesced, epochs.Current(), qPayload); merr != nil {
					return fmt.Errorf("send quiesced: %w", merr)
				}
			case MsgResume:
				if res.env.Epoch > epochs.Current() {
					if err := epochs.ValidateGrant(res.env.Epoch); err != nil {
						return err
					}
				}
				if cb.OnResume != nil {
					if rErr := cb.OnResume(ctx, epochs.Current()); rErr != nil {
						_ = sendWorkerEnvelope(MsgError, epochs.Current(), ErrorPayload{Message: rErr.Error()})
						continue
					}
				}
				if merr := sendWorkerEnvelope(MsgActiveAck, epochs.Current(), ActiveAckPayload{Epoch: epochs.Current()}); merr != nil {
					return fmt.Errorf("send resume active ack: %w", merr)
				}
			case MsgRetire:
				if cb.OnRetire != nil {
					cb.OnRetire()
				}
			case MsgShutdown:
				var cleanErr error
				if cb.OnShutdown != nil {
					cleanErr = cb.OnShutdown(ctx)
				}
				payload := CleanupAckPayload{CleanupConfirmed: cleanErr == nil}
				if cleanErr != nil {
					payload.Error = cleanErr.Error()
				}
				_ = sendWorkerEnvelope(MsgCleanupAck, epochs.Current(), payload)
				return cleanErr
			}
		}
	}
}

func acquireExclusiveLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock %s: %w", path, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("daemon lock %s is already held", path)
		}
		return nil, fmt.Errorf("flock %s: %w", path, err)
	}
	return f, nil
}

func writePortRecordAtomic(path string, port, pid int) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".daemon.port-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)

	data, err := json.Marshal(struct {
		Port int `json:"port"`
		PID  int `json:"pid"`
	}{Port: port, PID: pid})
	if err == nil {
		err = f.Chmod(0o600)
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func removeFileIfPIDMatches(path string, expectedPID int) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(string(data)); err == nil && pid == expectedPID {
		_ = os.Remove(path)
	}
}

func removePortRecordIfPIDMatches(path string, expectedPID int) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var rec struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(data, &rec) == nil && rec.PID == expectedPID {
		_ = os.Remove(path)
	}
}
