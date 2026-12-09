//go:build !linux

package supervisor

import "errors"

const (
	WorkerHelperArg        = "__daemon-worker"
	WorkerChannelEnv       = "MULTICA_SUPERVISOR_FD"
	WorkerGenIDEnv         = "MULTICA_WORKER_GEN_ID"
	WorkerSupervisorPIDEnv = "MULTICA_SUPERVISOR_PID"
)

var ErrMissingParentChannel = errors.New("worker requires an inherited supervisor socketpair channel")
