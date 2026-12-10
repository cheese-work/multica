package handler

import (
	"context"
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
