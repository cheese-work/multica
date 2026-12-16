//go:build linux

package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	defaultAttemptTimeout  = 4 * time.Second
	defaultDrainStallAfter = 30 * time.Minute
	drainPollInterval      = 100 * time.Millisecond

	defaultLogMaxMegabytes = 50
	defaultLogMaxBackups   = 3
	defaultLogMaxLineBytes = 16 << 10
)

// StateDegraded means neither worker can be proven safe to claim. No worker
// is started or resumed until the supervisor restarts.
const StateDegraded State = "degraded"

// workerProc is one supervised worker process and its IPC session.
type workerProc struct {
	sess     *workerSession
	cmd      *exec.Cmd
	info     WorkerInfo
	exited   chan struct{}
	exitErr  error
	supID    ProcessIdentity
	buildID  BuildIdentity
	workerID ProcessIdentity
}

type pendingTarget struct {
	attempt uint64
	target  Target
}

type txResult struct {
	receipt HandoverReceipt
	// committed is the candidate that became active; old is the incumbent that
	// became a drainer. Both are nil unless the receipt is HandoverCompleted.
	committed *workerProc
	old       *workerProc
	// requeue puts the target back as pending (a hold blocked it, not a defect).
	requeue bool
	degrade bool
}

func (s *Supervisor) attemptTimeout() time.Duration {
	if s.cfg.AttemptTimeout > 0 {
		return s.cfg.AttemptTimeout
	}
	return defaultAttemptTimeout
}

func (s *Supervisor) drainStallAfter() time.Duration {
	if s.cfg.DrainStallAfter > 0 {
		return s.cfg.DrainStallAfter
	}
	return defaultDrainStallAfter
}

// RequestHandover asks the supervisor to move to target. Only one candidate or
// drainer exists at a time, so a request made while one does coalesces to the
// latest target; the replaced one gets a superseded receipt.
func (s *Supervisor) RequestHandover(target Target) error {
	if target.WorkerBinary == "" {
		return errors.New("handover target needs a worker binary")
	}
	s.mu.Lock()
	if s.state == StateStopping || s.state == StateStopped {
		s.mu.Unlock()
		return fmt.Errorf("supervisor is %s", s.state)
	}
	s.queueHandoverLocked(target)
	s.mu.Unlock()
	s.wake()
	return nil
}

// queueHandoverLocked makes target the pending one. s.mu must be held.
func (s *Supervisor) queueHandoverLocked(target Target) {
	s.nextAttempt++
	if s.pending != nil {
		s.receipts = append(s.receipts, HandoverReceipt{
			Attempt: s.pending.attempt,
			Target:  s.pending.target,
			Outcome: HandoverSuperseded,
			Reason:  "replaced by a newer target before it started",
		})
	}
	s.pending = &pendingTarget{attempt: s.nextAttempt, target: target}
}

// requestReload serves a worker's request to move to the binary now on disk.
// The target is always the supervisor's own worker binary (re-resolved per
// request, see Config.ResolveWorkerBinary) and arguments: a
// worker only says that it wants a reload, never what to run. Only the active
// worker may ask, so a drainer or an unused candidate cannot move the profile.
//
// It hashes the binary on the caller's service channel, so it holds up that
// one worker's other service calls for the length of the read. It runs at most
// once per reload check.
func (s *Supervisor) requestReload(genID string) (HandoverRequestResult, error) {
	declined := func(reason string) (HandoverRequestResult, error) {
		return HandoverRequestResult{Reason: reason}, nil
	}
	s.mu.RLock()
	state, active := s.state, s.active
	s.mu.RUnlock()
	if state == StateStopping || state == StateStopped {
		return declined("supervisor is " + string(state))
	}
	if active == nil || active.GenerationID != genID {
		return declined("not the active worker")
	}
	binary := s.cfg.WorkerBinary
	if s.cfg.ResolveWorkerBinary != nil {
		var err error
		if binary, err = s.cfg.ResolveWorkerBinary(); err != nil {
			return HandoverRequestResult{}, fmt.Errorf("resolve worker binary: %w", err)
		}
	}
	id, err := VerifyBinaryFile(binary, "")
	if err != nil {
		return HandoverRequestResult{}, fmt.Errorf("verify worker binary: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.state == StateStopping || s.state == StateStopped:
		return declined("supervisor is " + string(s.state))
	case s.active == nil || s.active.GenerationID != genID:
		return declined("not the active worker")
	case s.active.BinaryDigest == id.Digest:
		return declined("unchanged: the binary on disk is already running")
	case s.inflightDigest == id.Digest:
		return declined("already starting: a handover to this binary is under way")
	case s.candidate != nil && s.candidate.BinaryDigest == id.Digest:
		return declined("already starting: a handover to this binary is under way")
	case s.pending != nil && s.pending.target.ExpectedHash == id.Digest:
		return declined("already pending: a handover to this binary is queued")
	}
	s.queueHandoverLocked(Target{WorkerBinary: binary, ExpectedHash: id.Digest})
	s.wake()
	return HandoverRequestResult{Requested: true}, nil
}

// SetMaintenance holds (true) or releases (false) the maintenance hold that
// forbids starting or activating a handover.
func (s *Supervisor) SetMaintenance(held bool) {
	s.mu.Lock()
	s.maintenance = held
	s.mu.Unlock()
	s.wake()
}

func (s *Supervisor) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Supervisor) maintenanceHeld() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.maintenance
}

func (s *Supervisor) grantNextEpoch() (uint64, error) {
	next := s.epochs.Current() + 1
	if err := s.epochs.ValidateGrant(next); err != nil {
		return 0, err
	}
	return next, nil
}

// startWorker launches target and waits until it proves it is prepared: digest,
// process identity and readiness all match. It claims nothing and registers
// nothing. On any failure the process is reaped before the error returns.
func (s *Supervisor) startWorker(ctx context.Context, target Target, supID ProcessIdentity, role string) (*workerProc, error) {
	buildID, err := VerifyBinaryFile(target.WorkerBinary, target.ExpectedHash)
	if err != nil {
		return nil, err
	}
	genID, err := NewGenerationID()
	if err != nil {
		return nil, err
	}
	parentSock, childSock, err := NewSocketPair()
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(buildID.ExecPath, s.cfg.WorkerArgs...)
	env := append([]string(nil), os.Environ()...)
	env = append(env, s.cfg.WorkerEnv...)
	env = append(env, target.WorkerEnv...)
	env = append(env,
		WorkerChannelEnv+"=3",
		WorkerGenIDEnv+"="+genID,
		WorkerSupervisorPIDEnv+"="+strconv.Itoa(supID.PID),
	)
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{childSock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var outR, outW, errR, errW *os.File
	if s.sink != nil {
		if outR, outW, err = os.Pipe(); err != nil {
			_ = parentSock.Close()
			_ = childSock.Close()
			return nil, fmt.Errorf("create worker stdout pipe: %w", err)
		}
		if errR, errW, err = os.Pipe(); err != nil {
			_ = parentSock.Close()
			_ = childSock.Close()
			_ = outR.Close()
			_ = outW.Close()
			return nil, fmt.Errorf("create worker stderr pipe: %w", err)
		}
		cmd.Stdout, cmd.Stderr = outW, errW
	}

	if err := cmd.Start(); err != nil {
		_ = parentSock.Close()
		_ = childSock.Close()
		for _, f := range []*os.File{outR, outW, errR, errW} {
			if f != nil {
				_ = f.Close()
			}
		}
		return nil, fmt.Errorf("start worker process: %w", err)
	}
	_ = childSock.Close()
	if s.sink != nil {
		_ = outW.Close()
		_ = errW.Close()
		go s.sink.pump(genID, "stdout", outR)
		go s.sink.pump(genID, "stderr", errR)
	}

	p := &workerProc{
		cmd:    cmd,
		exited: make(chan struct{}),
		supID:  supID,
		sess: &workerSession{
			sock:    parentSock,
			process: cmd.Process,
			genID:   genID,
		},
		buildID: buildID,
	}
	waitCh := make(chan error, 1)
	p.sess.waitCh = waitCh
	go func() {
		err := cmd.Wait()
		p.exitErr = err
		waitCh <- err
		close(p.exited)
	}()

	fail := func(err error) (*workerProc, error) {
		s.reapUnused(p)
		return nil, err
	}

	_ = parentSock.SetReadDeadline(time.Now().Add(s.cfg.PrepareTimeout))
	readDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = parentSock.SetReadDeadline(time.Now())
		case <-readDone:
		}
	}()
	prepEnv, err := ReadEnvelope(parentSock)
	close(readDone)
	_ = parentSock.SetReadDeadline(time.Time{})
	if err != nil {
		return fail(fmt.Errorf("read worker prepared: %w", err))
	}
	if err := prepEnv.Validate(genID, 0, 0); err != nil {
		return fail(err)
	}
	if prepEnv.Type != MsgPrepared {
		return fail(fmt.Errorf("%w: expected %s, got %s", ErrInvalidEnvelope, MsgPrepared, prepEnv.Type))
	}
	p.sess.inSeq = prepEnv.Seq

	var prep PreparedPayload
	if err := json.Unmarshal(prepEnv.Payload, &prep); err != nil {
		return fail(fmt.Errorf("%w: decode prepared payload: %w", ErrInvalidEnvelope, err))
	}
	if !prep.Ready {
		return fail(errors.New("worker reported not ready during preparation"))
	}
	if prep.BinaryDigest != buildID.Digest {
		return fail(fmt.Errorf("%w: worker reported %s, supervisor verified %s", ErrBuildDigestMismatch, prep.BinaryDigest, buildID.Digest))
	}
	workerID, err := ReadProcessIdentity(cmd.Process.Pid)
	if err != nil {
		return fail(fmt.Errorf("read worker process identity: %w", err))
	}
	if !workerID.Matches(prep.Worker) {
		return fail(fmt.Errorf("worker identity mismatch: proc=%+v, reported=%+v", workerID, prep.Worker))
	}
	p.workerID = workerID
	p.info = WorkerInfo{
		GenerationID:   genID,
		Role:           role,
		Process:        workerID,
		BinaryDigest:   buildID.Digest,
		TaskListenAddr: prep.TaskListenAddr,
		CLIVersion:     prep.CLIVersion,
		CLICommit:      prep.CLICommit,
	}
	return p, nil
}

// reapUnused stops a worker that never became active. It holds no tasks and has
// claimed nothing, so a signal is the whole cleanup; it returns once the exact
// child has exited.
func (s *Supervisor) reapUnused(p *workerProc) {
	if p == nil {
		return
	}
	select {
	case <-p.exited:
	default:
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.exited:
		case <-time.After(2 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.exited
		}
	}
	_ = p.sess.sock.Close()
}

// activateWorker grants epoch to a prepared worker and waits for its Active ACK
// until deadline. On success the worker's session is served.
func (s *Supervisor) activateWorker(ctx context.Context, p *workerProc, epoch uint64, deadline time.Time) error {
	sess := p.sess
	sess.epoch.Store(epoch)
	receipt := GenerationReceipt{
		GenerationID: sess.genID,
		Role:         RoleActive,
		Epoch:        epoch,
		Supervisor:   p.supID,
		Worker:       p.workerID,
		BinaryDigest: p.buildID.Digest,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	if err := WriteGenerationReceipt(filepath.Join(s.cfg.StateDir, "generations"), receipt); err != nil {
		return fmt.Errorf("persist generation receipt: %w", err)
	}
	if err := sess.sendEnvelope(MsgActivate, epoch, ActivatePayload{Epoch: epoch}); err != nil {
		return fmt.Errorf("send activate: %w", err)
	}
	timeout := time.Until(deadline)
	if timeout <= 0 {
		timeout = time.Millisecond
	}
	ack, err := s.readControlReply(ctx, sess, timeout)
	if err != nil {
		return fmt.Errorf("read active ack: %w", err)
	}
	if ack.Type != MsgActiveAck {
		return fmt.Errorf("%w: expected %s, got %s", ErrInvalidEnvelope, MsgActiveAck, ack.Type)
	}
	if err := s.startSessionReader(sess); err != nil {
		return err
	}
	p.info.Epoch = epoch
	return nil
}

func (s *Supervisor) setActive(p *workerProc) {
	s.mu.Lock()
	s.state = StateActive
	info := p.info
	info.Role = RoleActive
	s.active = &info
	s.mu.Unlock()
}

// runHandover is one atomic handover attempt. It never changes the active or
// drainer slots itself; the run loop applies the result it returns.
func (s *Supervisor) runHandover(ctx context.Context, active *workerProc, pt pendingTarget) txResult {
	rec := HandoverReceipt{Attempt: pt.attempt, Target: pt.target}
	res := txResult{}
	done := func(outcome HandoverOutcome, format string, args ...any) txResult {
		rec.Outcome = outcome
		if format != "" {
			rec.Reason = fmt.Sprintf(format, args...)
		}
		res.receipt = rec
		return res
	}

	cand, err := s.startWorker(ctx, pt.target, active.supID, RoleCandidate)
	if err != nil {
		return done(HandoverAbortedPrepare, "prepare: %v", err)
	}
	rec.CandidateGeneration = cand.sess.genID
	s.mu.Lock()
	candInfo := cand.info
	s.candidate = &candInfo
	s.mu.Unlock()
	clearCandidate := func() {
		s.mu.Lock()
		s.candidate = nil
		s.mu.Unlock()
	}
	defer clearCandidate()

	if s.maintenanceHeld() {
		s.reapUnused(cand)
		res.requeue = true
		return done(HandoverAbortedPrepare, "prepare: maintenance hold forbids activation")
	}
	if ctx.Err() != nil {
		s.reapUnused(cand)
		return done(HandoverAbortedPrepare, "prepare: supervisor stopping")
	}

	// Quiescence and activation share one deadline measured from here.
	t0 := time.Now()
	deadline := t0.Add(s.attemptTimeout())
	qctx, qcancel := context.WithDeadline(ctx, deadline)
	_, qerr := s.quiesceWorker(qctx, active.sess, "handover")
	qcancel()
	if qerr != nil {
		s.reapUnused(cand)
		return s.rollback(ctx, active, done, fmt.Sprintf("quiesce: %v", qerr), errors.Is(qerr, os.ErrDeadlineExceeded) || errors.Is(qerr, context.DeadlineExceeded))
	}
	s.setState(StateQuiesced)
	rec.QuiescedAfter = time.Since(t0)

	epoch, err := s.grantNextEpoch()
	if err != nil {
		s.reapUnused(cand)
		return s.rollback(ctx, active, done, fmt.Sprintf("grant epoch: %v", err), false)
	}
	actx, acancel := context.WithDeadline(ctx, deadline)
	aerr := s.activateWorker(actx, cand, epoch, deadline)
	acancel()
	if aerr != nil {
		// The candidate's epoch is revoked by killing it: it had no served
		// session, so it cannot have charged the budget or committed a claim.
		s.reapUnused(cand)
		return s.rollback(ctx, active, done, fmt.Sprintf("active ack: %v", aerr), false)
	}

	rec.ActiveAfter = time.Since(t0)
	res.committed, res.old = cand, active
	s.mu.Lock()
	info := cand.info
	info.Role = RoleActive
	s.active = &info
	oldInfo := active.info
	oldInfo.Role = RoleDrainer
	s.drainer = &oldInfo
	s.candidate = nil
	s.state = StateActive
	s.mu.Unlock()
	// Best effort: a drainer that misses this still stops on Shutdown.
	_ = active.sess.sendEnvelope(MsgRetire, active.sess.epoch.Load(), nil)
	return done(HandoverCompleted, "")
}

// rollback returns the incumbent to service after a failed attempt. A quiesce
// that missed its deadline may still commit, so its late answer is awaited
// first: nobody claims while the old claim boundary is unsettled.
func (s *Supervisor) rollback(ctx context.Context, active *workerProc, done func(HandoverOutcome, string, ...any) txResult, reason string, awaitLate bool) txResult {
	s.setState(StateQuiesced)
	degrade := func(why string) txResult {
		s.setState(StateDegraded)
		r := done(HandoverDegraded, "%s; %s", reason, why)
		r.degrade = true
		return r
	}
	if ctx.Err() != nil {
		return degrade("supervisor stopping")
	}
	if awaitLate {
		for {
			late, err := s.readControlReply(ctx, active.sess, s.cfg.PrepareTimeout)
			if err != nil {
				return degrade(fmt.Sprintf("old claim boundary not settled: %v", err))
			}
			if late.Type == MsgQuiesced || late.Type == MsgError {
				break
			}
		}
	}
	epoch, err := s.grantNextEpoch()
	if err != nil {
		return degrade(fmt.Sprintf("grant resume epoch: %v", err))
	}
	active.sess.epoch.Store(epoch)
	if err := active.sess.sendEnvelope(MsgResume, epoch, ResumePayload{Epoch: epoch}); err != nil {
		return degrade(fmt.Sprintf("send resume: %v", err))
	}
	ack, err := s.readControlReply(ctx, active.sess, s.cfg.PrepareTimeout)
	if err != nil {
		return degrade(fmt.Sprintf("read resume ack: %v", err))
	}
	if ack.Type != MsgActiveAck {
		return degrade(fmt.Sprintf("resume answered %s", ack.Type))
	}
	active.info.Epoch = epoch
	s.mu.Lock()
	info := active.info
	info.Role = RoleActive
	s.active = &info
	s.state = StateActive
	s.mu.Unlock()
	return done(HandoverRolledBack, "%s", reason)
}

// drained reports whether a drainer holds nothing: no tasks, no unsettled
// claim, and no ownership fact saying cleanup is incomplete.
func (s *Supervisor) drained(p *workerProc) bool {
	if s.budget == nil {
		return false
	}
	tasks, reservations := s.budget.GenerationHolds(p.sess.genID)
	if tasks != 0 || reservations != 0 {
		return false
	}
	if facts, ok := s.ownership.Facts(p.sess.genID); ok && !facts.Complete {
		return false
	}
	return true
}

type retireResult struct {
	proc *workerProc
	err  error
}

func (s *Supervisor) retire(p *workerProc) retireResult {
	err := s.shutdownWorker(p.sess)
	s.releaseGeneration(p.sess.genID, p.exited)
	return retireResult{proc: p, err: err}
}

// shutdownAll runs every worker's cleanup in parallel and joins the errors.
func (s *Supervisor) shutdownAll(procs ...*workerProc) error {
	var wg sync.WaitGroup
	errs := make([]error, len(procs))
	for i, p := range procs {
		if p == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.shutdownWorker(p.sess)
			s.releaseGeneration(p.sess.genID, p.exited)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// runLoop is the supervisor's single event loop: role changes, maintenance,
// stop and worker death notifications.
func (s *Supervisor) runLoop(ctx context.Context, active *workerProc) error {
	exits := make(chan *workerProc, 8)
	loopDone := make(chan struct{})
	defer close(loopDone)
	watch := func(p *workerProc) {
		go func() {
			select {
			case <-p.exited:
				select {
				case exits <- p:
				case <-loopDone:
				}
			case <-loopDone:
			}
		}()
	}
	watch(active)

	var (
		drainer    *workerProc
		drainSince time.Time
		txRunning  bool
		retiring   bool
		txCancel   context.CancelFunc
		txCh       = make(chan txResult, 1)
		retireCh   = make(chan retireResult, 1)
		tick       = time.NewTicker(drainPollInterval)
	)
	defer tick.Stop()

	apply := func(res txResult) {
		txRunning = false
		s.mu.Lock()
		s.inflightDigest = ""
		s.receipts = append(s.receipts, res.receipt)
		if res.requeue && s.pending == nil {
			s.nextAttempt++
			s.pending = &pendingTarget{attempt: s.nextAttempt, target: res.receipt.Target}
		}
		s.mu.Unlock()
		if res.committed != nil {
			active, drainer = res.committed, res.old
			drainSince = time.Now()
			watch(active)
		}
	}

	stop := func(cause error) error {
		s.setState(StateStopping)
		if txRunning {
			txCancel()
			apply(<-txCh)
		}
		if retiring {
			r := <-retireCh
			if r.err != nil {
				cause = errors.Join(cause, r.err)
			}
			retiring = false
			if drainer == r.proc {
				drainer = nil
			}
		}
		err := s.shutdownAll(active, drainer)
		s.mu.Lock()
		s.drainer = nil
		s.candidate = nil
		s.mu.Unlock()
		s.setState(StateStopped)
		if err != nil {
			return err
		}
		return cause
	}

	for {
		// Start the next handover once nothing else is in flight.
		s.mu.Lock()
		var next *pendingTarget
		if !txRunning && !retiring && drainer == nil && s.pending != nil && !s.maintenance && s.state == StateActive {
			next = s.pending
			s.pending = nil
			s.inflightDigest = next.target.ExpectedHash
		}
		s.mu.Unlock()
		if next != nil {
			txCtx, cancel := context.WithCancel(ctx)
			txCancel = cancel
			txRunning = true
			go func(act *workerProc, pt pendingTarget) {
				txCh <- s.runHandover(txCtx, act, pt)
				cancel()
			}(active, *next)
		}

		select {
		case <-ctx.Done():
			return stop(ctx.Err())
		case res := <-txCh:
			apply(res)
		case p := <-exits:
			switch {
			case p == active:
				err := fmt.Errorf("active worker exited unexpectedly: %w", p.exitErr)
				if p.exitErr == nil {
					err = errors.New("active worker exited unexpectedly")
				}
				return stop(err)
			case p == drainer && !retiring:
				// Its pipes are gone: whatever it held is unconfirmed, but the
				// budget must stop charging a dead generation.
				s.releaseGeneration(p.sess.genID, p.exited)
				drainer = nil
				s.mu.Lock()
				s.drainer = nil
				s.drainStalled = false
				s.mu.Unlock()
			}
		case r := <-retireCh:
			retiring = false
			if drainer == r.proc {
				drainer = nil
			}
			s.mu.Lock()
			s.drainer = nil
			s.drainStalled = false
			s.mu.Unlock()
		case <-s.kick:
		case <-tick.C:
			if drainer != nil && !retiring {
				if s.drained(drainer) {
					retiring = true
					go func(p *workerProc) { retireCh <- s.retire(p) }(drainer)
				} else if time.Since(drainSince) > s.drainStallAfter() {
					s.mu.Lock()
					s.drainStalled = true
					s.mu.Unlock()
				}
			}
		case req := <-s.controlCh:
			if txRunning || retiring || s.Snapshot().State == StateDegraded {
				req.resp <- controlResponse{err: errors.New("handover in progress")}
				continue
			}
			switch req.op {
			case controlOpQuiesce:
				qPayload, qerr := s.quiesceWorker(req.ctx, active.sess, req.reason)
				if qerr == nil {
					s.setState(StateQuiesced)
				}
				req.resp <- controlResponse{quiesced: qPayload, err: qerr}
			case controlOpResume:
				rerr := s.resumeWorker(req.ctx, active.sess)
				if rerr == nil {
					s.setState(StateActive)
				}
				req.resp <- controlResponse{err: rerr}
			}
		}
	}
}

// logSink fans every worker's stdout and stderr into one bounded, rotated file.
type logSink struct {
	mu      sync.Mutex
	w       *lumberjack.Logger
	maxLine int
}

func (s *Supervisor) openLogSink() (*logSink, error) {
	if s.cfg.LogPath == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.LogPath), 0o700); err != nil {
		return nil, fmt.Errorf("create worker log directory: %w", err)
	}
	pick := func(v, def int) int {
		if v > 0 {
			return v
		}
		return def
	}
	return &logSink{
		w: &lumberjack.Logger{
			Filename:   s.cfg.LogPath,
			MaxSize:    pick(s.cfg.LogMaxMegabytes, defaultLogMaxMegabytes),
			MaxBackups: pick(s.cfg.LogMaxBackups, defaultLogMaxBackups),
		},
		maxLine: pick(s.cfg.LogMaxLineBytes, defaultLogMaxLineBytes),
	}, nil
}

func (l *logSink) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.w.Close()
}

// pump copies r line by line into the log until the stream closes. A line
// longer than the cap keeps its head and drops the rest, so memory per stream
// is bounded and a runaway writer cannot grow the log past its rotation limit.
func (l *logSink) pump(genID, stream string, r *os.File) {
	defer r.Close()
	br := bufio.NewReaderSize(r, 32<<10)
	line := make([]byte, 0, l.maxLine)
	truncated := false
	flush := func() {
		if truncated {
			line = append(line, " [truncated]"...)
		}
		l.write(genID, stream, line)
		line = line[:0]
		truncated = false
	}
	for {
		chunk, isPrefix, err := br.ReadLine()
		if len(chunk) > 0 {
			room := l.maxLine - len(line)
			if room < len(chunk) {
				chunk = chunk[:max(room, 0)]
				truncated = true
			}
			line = append(line, chunk...)
		}
		if err != nil {
			if len(line) > 0 || truncated {
				flush()
			}
			if !errors.Is(err, io.EOF) {
				_ = err
			}
			return
		}
		if !isPrefix {
			flush()
		}
	}
}

func (l *logSink) write(genID, stream string, line []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = fmt.Fprintf(l.w, "%s gen=%s stream=%s %s\n", time.Now().UTC().Format(time.RFC3339Nano), genID, stream, line)
}
