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
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type State string

const (
	StateStarting State = "starting"
	StateActive   State = "active"
	StateStopping State = "stopping"
	StateStopped  State = "stopped"
)

var ErrSupervisorLost = errors.New("supervisor IPC channel or parent process lost")

type Config struct {
	Profile         string
	StateDir        string
	WorkerBinary    string
	ExpectedHash    string
	WorkerArgs      []string
	WorkerEnv       []string
	HealthPort      int
	CLIVersion      string
	CLICommit       string
	PrepareTimeout  time.Duration
	ShutdownTimeout time.Duration
}

type WorkerInfo struct {
	GenerationID string          `json:"generation_id"`
	Role         string          `json:"role"`
	Epoch        uint64          `json:"epoch"`
	Process      ProcessIdentity `json:"process"`
	BinaryDigest string          `json:"binary_digest"`
	CLIVersion   string          `json:"cli_version,omitempty"`
	CLICommit    string          `json:"cli_commit,omitempty"`
}

type Snapshot struct {
	State        State       `json:"state"`
	HealthPort   int         `json:"health_port"`
	Epoch        uint64      `json:"epoch"`
	ActiveWorker *WorkerInfo `json:"active_worker,omitempty"`
}

type Supervisor struct {
	cfg     Config
	epochs  EpochTracker
	mu      sync.RWMutex
	state   State
	port    int
	active  *WorkerInfo
	startAt time.Time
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
		cfg.ShutdownTimeout = 10 * time.Second
	}
	return &Supervisor{
		cfg:   cfg,
		state: StateStarting,
	}, nil
}

func (s *Supervisor) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var workerCopy *WorkerInfo
	if s.active != nil {
		cp := *s.active
		workerCopy = &cp
	}
	return Snapshot{
		State:        s.state,
		HealthPort:   s.port,
		Epoch:        s.epochs.Current(),
		ActiveWorker: workerCopy,
	}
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
func (s *Supervisor) Run(ctx context.Context) error {
	if err := os.MkdirAll(s.cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create supervisor state dir: %w", err)
	}
	lockPath := filepath.Join(s.cfg.StateDir, "daemon.lock")
	lockFile, err := acquireExclusiveLock(lockPath)
	if err != nil {
		return err
	}
	defer lockFile.Close()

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
	go func() {
		<-srvCtx.Done()
		_ = srv.Close()
	}()
	defer func() {
		srvCancel()
		<-srvDone
	}()

	buildID, err := VerifyBinaryFile(s.cfg.WorkerBinary, s.cfg.ExpectedHash)
	if err != nil {
		return err
	}
	supID, err := CurrentProcessIdentity()
	if err != nil {
		return fmt.Errorf("read supervisor process identity: %w", err)
	}

	genID, err := NewGenerationID()
	if err != nil {
		return err
	}

	parentSock, childSock, err := NewSocketPair()
	if err != nil {
		return err
	}
	defer parentSock.Close()

	cmd := exec.Command(buildID.ExecPath, s.cfg.WorkerArgs...)
	env := append([]string(nil), os.Environ()...)
	env = append(env, s.cfg.WorkerEnv...)
	env = append(env,
		WorkerChannelEnv+"=3",
		WorkerGenIDEnv+"="+genID,
		WorkerSupervisorPIDEnv+"="+strconv.Itoa(supPID),
	)
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{childSock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		_ = childSock.Close()
		return fmt.Errorf("start worker process: %w", err)
	}
	_ = childSock.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	cleanupChild := func() error {
		return s.shutdownWorker(parentSock, cmd.Process.Pid, waitCh, genID)
	}

	var outSeq uint64
	var inSeq uint64

	_ = parentSock.SetReadDeadline(time.Now().Add(s.cfg.PrepareTimeout))
	prepEnv, err := ReadEnvelope(parentSock)
	_ = parentSock.SetReadDeadline(time.Time{})
	if err != nil {
		_ = cleanupChild()
		return fmt.Errorf("read worker prepared: %w", err)
	}
	if err := prepEnv.Validate(genID, 0, inSeq); err != nil {
		_ = cleanupChild()
		return err
	}
	if prepEnv.Type != MsgPrepared {
		_ = cleanupChild()
		return fmt.Errorf("%w: expected %s, got %s", ErrInvalidEnvelope, MsgPrepared, prepEnv.Type)
	}
	inSeq = prepEnv.Seq

	var prep PreparedPayload
	if err := json.Unmarshal(prepEnv.Payload, &prep); err != nil {
		_ = cleanupChild()
		return fmt.Errorf("%w: decode prepared payload: %w", ErrInvalidEnvelope, err)
	}
	if !prep.Ready {
		_ = cleanupChild()
		return errors.New("worker reported not ready during preparation")
	}
	if prep.BinaryDigest != buildID.Digest {
		_ = cleanupChild()
		return fmt.Errorf("%w: worker reported %s, supervisor verified %s", ErrBuildDigestMismatch, prep.BinaryDigest, buildID.Digest)
	}
	workerID, err := ReadProcessIdentity(cmd.Process.Pid)
	if err != nil {
		_ = cleanupChild()
		return fmt.Errorf("read worker process identity: %w", err)
	}
	if !workerID.Matches(prep.Worker) {
		_ = cleanupChild()
		return fmt.Errorf("worker identity mismatch: proc=%+v, reported=%+v", workerID, prep.Worker)
	}

	const firstEpoch uint64 = 1
	if err := s.epochs.ValidateGrant(firstEpoch); err != nil {
		_ = cleanupChild()
		return err
	}

	receipt := GenerationReceipt{
		GenerationID: genID,
		Role:         RoleActive,
		Epoch:        firstEpoch,
		Supervisor:   supID,
		Worker:       workerID,
		BinaryDigest: buildID.Digest,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	if err := WriteGenerationReceipt(filepath.Join(s.cfg.StateDir, "generations"), receipt); err != nil {
		_ = cleanupChild()
		return fmt.Errorf("persist generation receipt: %w", err)
	}

	outSeq++
	actEnv, err := NewEnvelope(MsgActivate, genID, firstEpoch, outSeq, ActivatePayload{Epoch: firstEpoch})
	if err != nil {
		_ = cleanupChild()
		return err
	}
	if err := WriteEnvelope(parentSock, actEnv); err != nil {
		_ = cleanupChild()
		return fmt.Errorf("send activate: %w", err)
	}

	_ = parentSock.SetReadDeadline(time.Now().Add(s.cfg.PrepareTimeout))
	ackEnv, err := ReadEnvelope(parentSock)
	_ = parentSock.SetReadDeadline(time.Time{})
	if err != nil {
		_ = cleanupChild()
		return fmt.Errorf("read active ack: %w", err)
	}
	if err := ackEnv.Validate(genID, firstEpoch, inSeq); err != nil {
		_ = cleanupChild()
		return err
	}
	if ackEnv.Type != MsgActiveAck {
		_ = cleanupChild()
		return fmt.Errorf("%w: expected %s, got %s", ErrInvalidEnvelope, MsgActiveAck, ackEnv.Type)
	}

	s.mu.Lock()
	s.state = StateActive
	s.active = &WorkerInfo{
		GenerationID: genID,
		Role:         RoleActive,
		Epoch:        firstEpoch,
		Process:      workerID,
		BinaryDigest: buildID.Digest,
		CLIVersion:   prep.CLIVersion,
		CLICommit:    prep.CLICommit,
	}
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		s.setState(StateStopping)
		err = s.shutdownWorker(parentSock, cmd.Process.Pid, waitCh, genID)
		s.setState(StateStopped)
		if err != nil {
			return err
		}
		return ctx.Err()
	case waitErr := <-waitCh:
		s.setState(StateStopped)
		if waitErr != nil {
			return fmt.Errorf("active worker exited unexpectedly: %w", waitErr)
		}
		return errors.New("active worker exited unexpectedly")
	}
}

func (s *Supervisor) shutdownWorker(parentSock *os.File, workerPID int, waitCh <-chan error, genID string) error {
	env, err := NewEnvelope(MsgShutdown, genID, s.epochs.Current(), 999999, ShutdownPayload{Reason: "supervisor_shutdown"})
	if err == nil {
		_ = WriteEnvelope(parentSock, env)
	}

	readDone := make(chan error, 1)
	go func() {
		_ = parentSock.SetReadDeadline(time.Now().Add(s.cfg.ShutdownTimeout))
		var ack Envelope
		rerr := ReadEnvelopeInto(parentSock, &ack)
		_ = parentSock.SetReadDeadline(time.Time{})
		if rerr == nil && ack.Type != MsgCleanupAck {
			rerr = fmt.Errorf("unexpected shutdown response %q", ack.Type)
		}
		readDone <- rerr
	}()

	var ackErr error
	timer := time.NewTimer(s.cfg.ShutdownTimeout)
	defer timer.Stop()

	select {
	case waitErr := <-waitCh:
		select {
		case ackErr = <-readDone:
		default:
		}
		if waitErr != nil && ackErr != nil {
			return fmt.Errorf("worker exit %w (cleanup ack: %w)", waitErr, ackErr)
		}
		return nil
	case ackErr = <-readDone:
		select {
		case <-waitCh:
			return ackErr
		case <-timer.C:
		}
	case <-timer.C:
	}

	_ = syscall.Kill(workerPID, syscall.SIGTERM)
	select {
	case <-waitCh:
		return errors.New("worker required SIGTERM during shutdown")
	case <-time.After(2 * time.Second):
	}
	_ = syscall.Kill(workerPID, syscall.SIGKILL)
	<-waitCh
	return errors.New("worker required SIGKILL during shutdown")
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
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	return mux
}

type WorkerCallbacks struct {
	OnPrepared    func() (PreparedInfo, error)
	OnShutdown    func(ctx context.Context) error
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

	sigCtx, sigStop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer sigStop()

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
	var epochs EpochTracker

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

	outSeq++
	ackEnv, err := NewEnvelope(MsgActiveAck, genID, epochs.Current(), outSeq, ActiveAckPayload{Epoch: epochs.Current()})
	if err != nil {
		return err
	}
	if err := WriteEnvelope(conn, ackEnv); err != nil {
		return fmt.Errorf("send active ack: %w", err)
	}

	type readResult struct {
		env Envelope
		err error
	}
	msgCh := make(chan readResult, 1)
	go func() {
		for {
			env, rerr := ReadEnvelope(conn)
			msgCh <- readResult{env: env, err: rerr}
			if rerr != nil {
				return
			}
		}
	}()

	var parentDeathOnce sync.Once
	notifyParentDeath := func() {
		parentDeathOnce.Do(func() {
			if cb.OnParentDeath != nil {
				cb.OnParentDeath()
			}
		})
	}

	ppidTicker := time.NewTicker(100 * time.Millisecond)
	defer ppidTicker.Stop()

	for {
		select {
		case <-sigCtx.Done():
			notifyParentDeath()
			return ErrSupervisorLost
		case <-ppidTicker.C:
			if os.Getppid() != supervisorPID {
				notifyParentDeath()
				return ErrSupervisorLost
			}
		case res := <-msgCh:
			if res.err != nil {
				if errors.Is(res.err, io.EOF) || errors.Is(res.err, io.ErrUnexpectedEOF) {
					notifyParentDeath()
					return ErrSupervisorLost
				}
				notifyParentDeath()
				return fmt.Errorf("%w: %w", ErrSupervisorLost, res.err)
			}
			if err := res.env.Validate(genID, epochs.Current(), inSeq); err != nil {
				return err
			}
			inSeq = res.env.Seq
			if res.env.Type == MsgShutdown {
				var cleanErr error
				if cb.OnShutdown != nil {
					cleanErr = cb.OnShutdown(ctx)
				}
				outSeq++
				payload := CleanupAckPayload{CleanupConfirmed: cleanErr == nil}
				if cleanErr != nil {
					payload.Error = cleanErr.Error()
				}
				ack, merr := NewEnvelope(MsgCleanupAck, genID, epochs.Current(), outSeq, payload)
				if merr == nil {
					_ = WriteEnvelope(conn, ack)
				}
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
