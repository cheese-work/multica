package service

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestCodexRuntimeCrashRetriesWithinBudgetAndRetiresSession(t *testing.T) {
	const raw = `exec_command failed: CreateProcess { message: "Failed to create unified exec process: No such file or directory (os error 2)" }; failed to record rollout items: thread 01a24046-2f25-7080-aaf9-94fcc890b5ac not found`
	reason := taskfailure.NormalizeDaemonReason(string(taskfailure.ReasonAgentUnknown), raw).String()
	if reason != taskfailure.ReasonRuntimeRecovery.String() {
		t.Fatalf("reason = %q, want %q", reason, taskfailure.ReasonRuntimeRecovery)
	}
	if !ResumeUnsafeFailure(reason, raw) {
		t.Fatal("Codex runtime crash must retire the broken session before retry")
	}
	if !retryEligible(reason, dbTask(1, 2)) {
		t.Fatal("first attempt must be retryable")
	}
	if retryEligible(reason, dbTask(2, 2)) {
		t.Fatal("retry must stop at MaxAttempts")
	}
}

func dbTask(attempt, maxAttempts int32) db.AgentTaskQueue {
	return db.AgentTaskQueue{Attempt: attempt, MaxAttempts: maxAttempts, IssueID: pgtype.UUID{Bytes: [16]byte{1}, Valid: true}}
}
