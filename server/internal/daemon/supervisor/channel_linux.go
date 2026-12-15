//go:build linux

package supervisor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func shutdownSocket(conn io.Closer) {
	if f, ok := conn.(*os.File); ok {
		if rc, err := f.SyscallConn(); err == nil {
			_ = rc.Control(func(fd uintptr) {
				_ = unix.Shutdown(int(fd), unix.SHUT_RDWR)
			})
		}
	}
}

const (
	// WorkerHelperArg is os.Args[1] for a supervisor-launched worker process.
	WorkerHelperArg = "__daemon-worker"

	WorkerChannelEnv       = "MULTICA_SUPERVISOR_FD"
	WorkerGenIDEnv         = "MULTICA_WORKER_GEN_ID"
	WorkerSupervisorPIDEnv = "MULTICA_SUPERVISOR_PID"
)

var (
	ErrMissingParentChannel = errors.New("worker requires an inherited supervisor socketpair channel")
	ErrUnsupportedPlatform  = errors.New("linux daemon supervisor is only supported on linux")
)

// NewSocketPair creates a connected AF_UNIX SOCK_STREAM socketpair with CLOEXEC
// on both ends. Passing childFD in exec.Cmd.ExtraFiles clears CLOEXEC on the
// duplicated descriptor inside the child process.
func NewSocketPair() (parentConn *os.File, childFD *os.File, err error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("create supervisor socketpair: %w", err)
	}
	// Only the supervisor's end is non-blocking: that makes it pollable, so read
	// deadlines and ctx aborts work. The worker's end stays blocking.
	if err := unix.SetNonblock(fds[0], true); err != nil {
		_ = unix.Close(fds[0])
		_ = unix.Close(fds[1])
		return nil, nil, fmt.Errorf("make supervisor socket pollable: %w", err)
	}
	return os.NewFile(uintptr(fds[0]), "supervisor-parent"),
		os.NewFile(uintptr(fds[1]), "supervisor-child"),
		nil
}

// AdoptWorkerChannel validates that the current process was launched directly
// by a supervisor with an inherited AF_UNIX stream socketpair, binds
// PR_SET_PDEATHSIG=SIGTERM, and verifies the parent PID did not already change.
func AdoptWorkerChannel(getenv func(string) string) (conn *os.File, genID string, supervisorPID int, err error) {
	rawFD := strings.TrimSpace(getenv(WorkerChannelEnv))
	if rawFD == "" {
		return nil, "", 0, ErrMissingParentChannel
	}
	fd, parseErr := strconv.Atoi(rawFD)
	if parseErr != nil || fd < 3 {
		return nil, "", 0, fmt.Errorf("%w: invalid fd %q", ErrMissingParentChannel, rawFD)
	}

	genID = strings.TrimSpace(getenv(WorkerGenIDEnv))
	if genID == "" {
		return nil, "", 0, fmt.Errorf("%w: missing generation id", ErrMissingParentChannel)
	}

	rawPPID := strings.TrimSpace(getenv(WorkerSupervisorPIDEnv))
	supervisorPID, parseErr = strconv.Atoi(rawPPID)
	if parseErr != nil || supervisorPID <= 1 {
		return nil, "", 0, fmt.Errorf("%w: invalid supervisor pid %q", ErrMissingParentChannel, rawPPID)
	}

	soType, sockErr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if sockErr != nil || soType != unix.SOCK_STREAM {
		return nil, "", 0, fmt.Errorf("%w: inherited fd is not a stream socket", ErrMissingParentChannel)
	}
	sa, addrErr := unix.Getsockname(fd)
	if addrErr != nil {
		return nil, "", 0, fmt.Errorf("%w: inherited fd has no socket address", ErrMissingParentChannel)
	}
	if _, isUnix := sa.(*unix.SockaddrUnix); !isUnix {
		return nil, "", 0, fmt.Errorf("%w: inherited fd is not AF_UNIX", ErrMissingParentChannel)
	}

	unix.CloseOnExec(fd)

	if prctlErr := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGTERM), 0, 0, 0); prctlErr != nil {
		return nil, "", 0, fmt.Errorf("arm PR_SET_PDEATHSIG: %w", prctlErr)
	}
	if os.Getppid() != supervisorPID {
		return nil, "", 0, fmt.Errorf("supervisor pid %d already exited before worker channel adoption (ppid=%d)", supervisorPID, os.Getppid())
	}

	return os.NewFile(uintptr(fd), "supervisor-worker"), genID, supervisorPID, nil
}
