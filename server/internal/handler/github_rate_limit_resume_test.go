package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12263: the daemon reports a run's GitHub rate limit; the server keeps one
// pending resume for the issue, wakes the issue's agent after the reset, and
// never moves the issue.
func TestDaemonReportsGitHubRateLimitAndServerWakesTheIssue(t *testing.T) {
	ctx := context.Background()
	runtimeID := createClaimReclaimRuntime(t, ctx, "Rate limit runtime")
	agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Rate limit agent")
	dbfx.Cleanup(t, `DELETE FROM github_rate_limit_resume WHERE issue_id = $1`, issueID)
	dbfx.Cleanup(t, `DELETE FROM activity_log WHERE issue_id = $1`, issueID)
	dbfx.Exec(t, `UPDATE issue SET status='in_progress', assignee_type='agent', assignee_id=$2 WHERE id=$1`, issueID, agentID)
	taskID := dbfx.Task(t, agentID, testutil.Cols{"status": "running", "runtime_id": runtimeID, "issue_id": issueID, "started_at": testutil.Raw("now()")})
	report := func(body any) *testutil.Response {
		req := withURLParam(newOwnerDaemonRequest("POST", "/api/daemon/tasks/"+taskID+"/github-rate-limit", body), "taskId", taskID)
		return testutil.Call(t, testHandler.ReportTaskGitHubRateLimit, req)
	}

	report(map[string]string{}).Want(http.StatusBadRequest)
	if n := countRows(t, `SELECT count(*) FROM github_rate_limit_resume WHERE issue_id=$1`, issueID); n != 0 {
		t.Fatalf("a report with no reset_at scheduled %d rows", n)
	}

	reset := time.Now().Add(2 * time.Minute)
	report(map[string]string{"reset_at": reset.UTC().Format(time.RFC3339)}).Want(http.StatusOK)
	report(map[string]string{"reset_at": reset.UTC().Format(time.RFC3339)}).Want(http.StatusOK) // repeat: still one row
	if n := countRows(t, `SELECT count(*) FROM github_rate_limit_resume WHERE issue_id=$1 AND settled_at IS NULL`, issueID); n != 1 {
		t.Fatalf("pending rows = %d, want 1", n)
	}

	var pending []struct {
		IssueID string    `json:"issue_id"`
		ResetAt time.Time `json:"reset_at"`
		WakeAt  time.Time `json:"wake_at"`
	}
	testutil.Call(t, testHandler.ListGitHubRateLimitResumes, newRequest("GET", "/api/github-rate-limit-resumes", nil)).Want(http.StatusOK).JSON(&pending)
	if len(pending) != 1 || pending[0].IssueID != issueID || !pending[0].WakeAt.After(pending[0].ResetAt) {
		t.Fatalf("pending list = %+v, want the one waiting issue with wake after reset", pending)
	}

	dbfx.Exec(t, `UPDATE agent_task_queue SET status='failed', completed_at=now() WHERE id=$1`, taskID)
	if n, err := testHandler.TaskService.WakeDueGitHubRateLimitResumes(ctx, reset.Add(time.Minute), cheeseStopPrefix); err != nil || n != 1 {
		t.Fatalf("sweep woke %d, err %v; want 1", n, err)
	}
	if n := countRows(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status IN ('queued','dispatched')`, issueID); n != 1 {
		t.Fatalf("queued resume runs = %d, want 1", n)
	}
	testutil.Call(t, testHandler.ListGitHubRateLimitResumes, newRequest("GET", "/api/github-rate-limit-resumes", nil)).Want(http.StatusOK).JSON(&pending)
	if len(pending) != 0 {
		t.Fatalf("after the wake the issue still lists as waiting: %+v", pending)
	}
	var status string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id=$1`, issueID).Scan(&status)
	if status != "in_progress" {
		t.Fatalf("issue status = %s, want in_progress", status)
	}
}
