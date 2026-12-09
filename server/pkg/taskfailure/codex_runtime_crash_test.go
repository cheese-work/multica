package taskfailure

import "testing"

func TestNormalizeDaemonReasonUpgradesCodexRuntimeCrashes(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"exec process":           `exec_command failed: CreateProcess { message: "Failed to create unified exec process: No such file or directory (os error 2)" }`,
		"missing rollout thread": "failed to record rollout items: thread 01a24046-2f25-7080-aaf9-94fcc890b5ac not found",
	} {
		t.Run(name, func(t *testing.T) {
			for _, reason := range []string{string(ReasonAgentUnknown), string(ReasonAgentProcessFailure), "agent_error"} {
				if got := NormalizeDaemonReason(reason, raw); got != ReasonRuntimeRecovery {
					t.Errorf("NormalizeDaemonReason(%q, crash) = %q, want %q", reason, got, ReasonRuntimeRecovery)
				}
			}
		})
	}
}
