package service

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12738: a run that failed or was cancelled before the agent process
// launched (started_at IS NULL, no applied_model) never ran a model turn. It is
// no author-lab evidence: counting it adds lab "unknown" and refuses every
// cross-lab reviewer. A run that did start still fails closed.

// taskAt queues a run in the given status with the given dispatch/start state.
func (x intakeFx) taskAt(t *testing.T, status string, dispatched, started bool) string {
	t.Helper()
	id := x.task(t, false)
	x.f.Exec(t, `UPDATE agent_task_queue SET status = $2,
		dispatched_at = CASE WHEN $3 THEN now() ELSE NULL END,
		started_at = CASE WHEN $4 THEN now() ELSE NULL END,
		applied_model = NULL WHERE id = $1`, id, status, dispatched, started)
	return id
}

func TestIssueAuthorsExcludePreStartTerminalRuns(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     string
		dispatched bool
	}{
		{"failed after dispatch", "failed", true},
		{"cancelled after dispatch", "cancelled", true},
		{"failed before dispatch", "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newIntakeFx(t)
			task := x.taskAt(t, tc.status, tc.dispatched, false)
			if x.authors(t)[task] {
				t.Fatalf("%s run %s that never started counted as author evidence", tc.status, task)
			}
		})
	}
}

func TestIssueAuthorsKeepStartedRunsWithUnmappedModel(t *testing.T) {
	for _, status := range []string{"failed", "completed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			x := newIntakeFx(t)
			task := x.taskAt(t, status, true, true)
			got, err := IssueAuthors(context.Background(), x.f.q, util.MustParseUUID(x.issue), nil)
			if err != nil {
				t.Fatalf("IssueAuthors: %v", err)
			}
			for _, a := range got {
				if a.TaskID == task {
					if a.Lab != LabUnknown {
						t.Fatalf("started %s run lab = %q, want %q", status, a.Lab, LabUnknown)
					}
					return
				}
			}
			t.Fatalf("started %s run %s with no model was dropped; it must fail closed as unknown", status, task)
		})
	}
}

// A pre-start run whose branch or task key matches a linked PR keeps the
// fail-closed authorship the PR guard gives every run.
func TestIssueAuthorsKeepPreStartRunMatchedByLinkedPR(t *testing.T) {
	x := newIntakeFx(t)
	task := x.taskAt(t, "failed", true, false)
	var short string
	x.f.QueryRow(t, `SELECT right(replace($1::text, '-', ''), 12)`, task).Scan(&short)
	var pr string
	x.f.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at, head_sha, branch)
		VALUES ($1, 1, 'cheese-work', 'multica', 12738, 't', 'open', 'https://github.com/cheese-work/multica/pull/12738', now(), now(), 'head-1', $2) RETURNING id`,
		x.f.WorkspaceID, "agent/e5/che-1-"+short).Scan(&pr)
	x.f.Cleanup(t, `DELETE FROM github_pull_request WHERE id=$1`, pr)
	x.f.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1,$2)`, x.issue, pr)
	x.f.Cleanup(t, `DELETE FROM issue_pull_request WHERE issue_id=$1 AND pull_request_id=$2`, x.issue, pr)
	if !x.authors(t)[task] {
		t.Fatalf("pre-start run %s matched by a linked PR lost authorship (fail closed)", task)
	}
}
