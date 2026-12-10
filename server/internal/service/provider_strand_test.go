package service

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// CHE-12184: a terminal provider failure with no failover target must not strand
// the issue with 0 runs. The issue moves to the workflow's blocked step and the
// blocked handler gets a run.

// strandWorkflow gives the issue a workflow whose blocked step is handled by
// handler, so the strand move has a handler to wake.
func strandWorkflow(t *testing.T, f *delegatedFailureFixture, handler string) {
	t.Helper()
	steps := `[{"status_key":"in_progress","handler":{"type":"agent","id":"` + f.coordinator + `"}},` +
		`{"status_key":"blocked","handler":{"type":"agent","id":"` + handler + `"}}]`
	var workflowID string
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO issue_workflow (workspace_id, name, description, initial_status_key, steps)
		VALUES ($1, 'Strand test '||gen_random_uuid()::text, '', 'todo', $2::jsonb) RETURNING id::text`,
		f.workspaceID, steps).Scan(&workflowID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.pool.Exec(context.Background(), `UPDATE issue SET workflow_id = NULL WHERE workflow_id = $1`, workflowID)
		f.pool.Exec(context.Background(), `DELETE FROM issue_workflow WHERE id = $1`, workflowID)
	})
	f.pool.Exec(context.Background(), `UPDATE issue SET workflow_id = $2 WHERE id = $1`, f.issueID, workflowID)
}

func TestProviderFailureWithoutFailoverMovesIssueToBlocked(t *testing.T) {
	reasons := []string{
		string(taskfailure.ReasonAgentProviderPolicyRefusal),
		string(taskfailure.ReasonAgentProviderQuotaLimit),
		string(taskfailure.ReasonAgentProviderAuthOrAccess),
	}
	for _, reason := range reasons {
		t.Run(reason, func(t *testing.T) {
			f, svc, rows := routingFailoverFixture(t, "in_progress")
			setRoutingAgent(t, rows, f, f.coordinator, "")
			strandWorkflow(t, f, f.worker)
			failSource(t, svc, f, reason)
			if got := rows.Count(t, `SELECT count(*) FROM issue WHERE id = $1 AND status = 'blocked' AND assignee_id = $2`,
				f.issueID, f.worker); got != 1 {
				t.Fatalf("issue not moved to blocked with the blocked handler assigned, count = %d", got)
			}
			if got := fallbackRuns(t, rows, f, f.worker); got != 1 {
				t.Fatalf("blocked handler runs = %d, want 1", got)
			}
		})
	}
}

func TestProviderFailureStrandIgnoresOtherCases(t *testing.T) {
	cases := []struct {
		name   string
		status string
		reason string
		queued bool
	}{
		{name: "not a provider failure", status: "in_progress", reason: "agent_error.process_failure"},
		{name: "status is not an agent-work step", status: "in_review", reason: string(taskfailure.ReasonAgentProviderPolicyRefusal)},
		{name: "a successor run already exists", status: "in_progress", reason: string(taskfailure.ReasonAgentProviderPolicyRefusal), queued: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, svc, rows := routingFailoverFixture(t, tc.status)
			setRoutingAgent(t, rows, f, f.coordinator, "")
			strandWorkflow(t, f, f.worker)
			if tc.queued {
				rows.Exec(t, `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority)
					VALUES ($1, $2, $3, 'queued', 0)`, f.coordinator, f.runtimeID, f.issueID)
			}
			failSource(t, svc, f, tc.reason)
			if got := rows.Count(t, `SELECT count(*) FROM issue WHERE id = $1 AND status = $2 AND assignee_id = $3`,
				f.issueID, tc.status, f.coordinator); got != 1 {
				t.Fatal("issue status or assignee changed")
			}
		})
	}
}
