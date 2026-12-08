package service

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestRetryRespectsIssueStepAndOwner(t *testing.T) {
	for _, path := range []string{"fail", "sweeper"} {
		for _, tc := range []struct {
			name, status string
			otherOwner   bool
			assignment   bool
			wantRetry    bool
		}{
			{"current", "in_progress", false, false, true},
			{"step moved", "agent_review", false, false, false},
			{"owner changed", "in_progress", true, false, false},
			{"assignment owner changed", "in_progress", true, true, false},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				f, _, issue, agent := wakeFixture(t)
				owner := agent
				if tc.otherOwner {
					owner = f.privateAgentOwnedBy(t, f.UserID, "other")
				}
				f.Exec(t, "UPDATE issue SET status=$2, assignee_type='agent', assignee_id=$3 WHERE id=$1", issue, tc.status, owner)
				state := "running"
				if path == "sweeper" {
					state = "failed"
				}
				cols := testutil.Cols{
					"issue_id": issue, "status": state, "failure_reason": "timeout",
					"attempt": 1, "max_attempts": 2,
					"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
				}
				if tc.assignment {
					cols["trigger_evidence_kind"] = "issue_assignment"
				} else {
					cols["workflow_step"] = "in_progress"
				}
				task := f.Task(t, agent, cols)
				ctx := context.Background()
				id := parseTestUUID(t, task)
				if path == "fail" {
					if _, err := f.svc.TaskSvc.FailTask(ctx, id, "timeout", "", "", "", "timeout", false, "", ""); err != nil {
						t.Fatal(err)
					}
				} else {
					parent, err := f.q.GetAgentTask(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = f.svc.TaskSvc.MaybeRetryFailedTask(ctx, parent); err != nil {
						t.Fatal(err)
					}
				}
				children := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE parent_task_id=$1 AND status='queued'", task)
				if (children > 0) != tc.wantRetry {
					t.Fatalf("queued retries = %d, want retry %v", children, tc.wantRetry)
				}
			})
		}
	}
}
