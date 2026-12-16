package service

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestFailureWakeupWaitsForRetryOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		wantRetry    bool
	}{
		{"retry pending", "agent_error.provider_network", true},
		{"terminal failure", "agent_error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, wakeups, issue, agent := wakeFixture(t)
			w := wakeCreate(t, f, wakeups, issue, WakeupInput{AgentID: agent, Kind: "event", EventTypes: []string{"task.failed"}, Instruction: "check failure"})
			task := f.Task(t, agent, testutil.Cols{
				"issue_id": issue, "status": "running", "attempt": 1, "max_attempts": 3,
				"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
			})
			ctx := context.Background()
			if _, err := f.svc.TaskSvc.FailTask(ctx, parseTestUUID(t, task), "failure", "", "", "", tc.reason, false, "", ""); err != nil {
				t.Fatal(err)
			}
			children := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE parent_task_id=$1 AND status='queued'", task)
			if (children > 0) != tc.wantRetry {
				t.Fatalf("queued retries = %d, want retry %v", children, tc.wantRetry)
			}
			receipts := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND event_type='task.failed' AND event_key=$2", w.ID, task+":failed")
			if (receipts == 0) != tc.wantRetry {
				t.Fatalf("failure receipts = %d, retry pending = %v", receipts, tc.wantRetry)
			}
		})
	}
}
