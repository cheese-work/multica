package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12232: a retry run of the issue's own assignee continues the issue's
// open draft PR branch instead of opening a duplicate PR.

func TestContinuationPinForTask(t *testing.T) {
	ctx := context.Background()
	runtime := handlerTestRuntimeID(t)
	author := dbfx.Agent(t, "continuation-author", runtime)
	other := dbfx.Agent(t, "continuation-other", runtime)
	issue := dbfx.Issue(t, "continuation issue", testutil.Cols{"assignee_type": "agent", "assignee_id": author})
	otherIssue := dbfx.Issue(t, "continuation other issue", testutil.Cols{"assignee_type": "agent", "assignee_id": author})

	newPR := func(number int, state, branch string, sameRepo bool, linkTo string) string {
		var id string
		dbfx.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, branch, head_repo_same, pr_created_at, pr_updated_at)
			VALUES ($1, 1, 'Acme', 'Widget', $2, 'pr', $3, 'https://github.com/Acme/Widget/pull/1', $4, $5, now(), now()) RETURNING id::text`,
			testWorkspaceID, number, state, branch, sameRepo).Scan(&id)
		dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1::uuid`, id)
		dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1::uuid`, id)
		dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2::uuid)`, linkTo, id)
		return id
	}
	task := func(agent string) string {
		return dbfx.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": runtime, "status": "completed"})
	}
	pin := func(taskID string) (string, string) {
		return testHandler.continuationPinForTask(ctx, parseUUID(testWorkspaceID), parseUUID(taskID))
	}
	setPR := func(id, col string, val any) {
		dbfx.Exec(t, `UPDATE github_pull_request SET `+col+`=$1 WHERE id=$2::uuid`, val, id)
	}

	const branch = "agent/author/che-1-abc123"
	const wantRepo = "github.com/acme/widget"
	own := task(author)

	// No PR yet: nothing to continue.
	if b, r := pin(own); b != "" || r != "" {
		t.Fatalf("no PR: pin = %q %q, want empty", b, r)
	}

	prID := newPR(1, "draft", branch, true, issue)
	if b, r := pin(own); b != branch || r != wantRepo {
		t.Fatalf("draft PR: pin = %q %q, want %q %q", b, r, branch, wantRepo)
	}
	setPR(prID, "state", "open")
	if b, _ := pin(own); b != branch {
		t.Fatalf("open PR: pin = %q, want %q", b, branch)
	}

	// Every refusal below must leave the run unpinned.
	for _, c := range []struct {
		name string
		col  string
		val  any
	}{
		{"merged PR", "state", "merged"},
		{"closed PR", "state", "closed"},
		{"fork PR", "head_repo_same", false},
		{"default branch", "branch", "main"},
		{"human branch", "branch", "feature/x"},
		{"no head ref", "branch", ""},
	} {
		setPR(prID, "state", "open")
		setPR(prID, "head_repo_same", true)
		setPR(prID, "branch", branch)
		setPR(prID, c.col, c.val)
		if b, r := pin(own); b != "" || r != "" {
			t.Errorf("%s: pin = %q %q, want empty", c.name, b, r)
		}
	}
	setPR(prID, "state", "open")
	setPR(prID, "head_repo_same", true)
	setPR(prID, "branch", branch)

	// Another agent's run on the same issue is not the assignee: no pin.
	if b, _ := pin(task(other)); b != "" {
		t.Errorf("non-assignee run pinned %q", b)
	}
	// A PR linked to another issue never pins this issue's run.
	newPR(2, "open", "agent/author/che-2-def456", true, otherIssue)
	dbfx.Exec(t, `DELETE FROM issue_pull_request WHERE issue_id=$1 AND pull_request_id=$2::uuid`, issue, prID)
	if b, _ := pin(own); b != "" {
		t.Errorf("cross-issue PR pinned %q", b)
	}
	// Another workspace never reads this workspace's rows.
	foreignWS := dbfx.Workspace(t, "Continuation Foreign", "continuation-foreign-ws")
	if b, _ := testHandler.continuationPinForTask(ctx, parseUUID(foreignWS), parseUUID(own)); b != "" {
		t.Errorf("cross-workspace pin %q", b)
	}
}

// The claim response is what carries the pin to the daemon: a retry run of the
// issue's assignee gets the open PR branch with continue_pr, and a run with no
// PR to continue gets neither.
func TestClaimCarriesContinuationPin(t *testing.T) {
	ctx := context.Background()
	runtime := createClaimReclaimRuntime(t, ctx, "Continuation claim runtime")
	author := dbfx.Agent(t, "continuation-claim-author", runtime)
	issue := dbfx.Issue(t, "continuation claim issue", testutil.Cols{"assignee_type": "agent", "assignee_id": author})

	claim := func() (string, string, string, bool) {
		t.Helper()
		taskID := dbfx.Task(t, author, testutil.Cols{"issue_id": issue, "runtime_id": runtime, "status": "queued"})
		req := withURLParam(newOwnerDaemonRequest("POST", "/api/daemon/runtimes/"+runtime+"/tasks/claim", nil), "runtimeId", runtime)
		var resp struct {
			Task *struct {
				ID           string `json:"id"`
				IntakeRun    bool   `json:"intake_run"`
				ContinuePR   bool   `json:"continue_pr"`
				PinnedBranch string `json:"pinned_branch"`
				PinnedRepo   string `json:"pinned_repo"`
			} `json:"task"`
		}
		testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK).JSON(&resp)
		if resp.Task == nil || resp.Task.ID != taskID || resp.Task.IntakeRun {
			t.Fatalf("claim = %+v, want the queued non-intake task %s", resp.Task, taskID)
		}
		// Only one task per issue and agent may be pending.
		dbfx.Exec(t, `UPDATE agent_task_queue SET status='completed' WHERE id=$1::uuid`, taskID)
		return resp.Task.PinnedBranch, resp.Task.PinnedRepo, taskID, resp.Task.ContinuePR
	}

	if b, r, _, cont := claim(); b != "" || r != "" || cont {
		t.Fatalf("no PR: claim pinned %q %q continue_pr=%v, want none", b, r, cont)
	}

	const branch = "agent/author/che-1-abc123"
	var prID string
	dbfx.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, branch, head_repo_same, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'Acme', 'Widget', 1, 'pr', 'draft', 'https://github.com/Acme/Widget/pull/1', $2, true, now(), now()) RETURNING id::text`,
		testWorkspaceID, branch).Scan(&prID)
	dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1::uuid`, prID)
	dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1::uuid`, prID)
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2::uuid)`, issue, prID)

	b, r, _, cont := claim()
	if b != branch || r != "github.com/acme/widget" || !cont {
		t.Fatalf("claim pinned %q %q continue_pr=%v, want %s github.com/acme/widget true", b, r, cont, branch)
	}
}
