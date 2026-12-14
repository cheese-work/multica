package handler

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func prAuthorsRequest(taskID string, q url.Values) *http.Request {
	return withURLParam(newOwnerDaemonRequest("GET", "/api/daemon/tasks/"+taskID+"/pr-authors?"+q.Encode(), nil), "taskId", taskID)
}

// prAuthorsRoleRow records the workflow step a task ran at, as the workflow engine does.
func prAuthorsRoleRow(t *testing.T, issueID, taskID, role, status string) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'workflow_role', jsonb_build_object('task_id', $3::text, 'role', $4::text, 'status', $5::text))`,
		testWorkspaceID, issueID, taskID, role, status)
}

// The broker's merge guard reads who wrote the head, and which agent is asking,
// for a PR linked to the asking task's own issue. The author set is the PR
// author plus every agent that ran a work step, and never the merging run.
func TestDaemonTaskPRAuthorsReturnsTheCompleteAuthorSet(t *testing.T) {
	f := newSignersFixture(t, true)
	f.pass(t, time.Now().Add(-time.Hour))
	second := createHandlerTestAgent(t, "pr-authors-second-writer", nil)
	secondTask := createHandlerTestTaskForAgentOnIssue(t, second, f.issueID)
	prAuthorsRoleRow(t, f.issueID, secondTask, "agent", "in_progress")
	merger := createHandlerTestAgent(t, "pr-authors-merger", nil)
	mergerTask := createHandlerTestTaskForAgentOnIssue(t, merger, f.issueID)
	prAuthorsRoleRow(t, f.issueID, mergerTask, "agent", "in_review")

	var got daemonPRAuthorsResponse
	testutil.Call(t, testHandler.GetDaemonTaskPRAuthors, prAuthorsRequest(mergerTask, f.query("acme/widget", signersTestHead, ""))).Want(http.StatusOK).JSON(&got)
	if got.MergerAgentID != merger {
		t.Fatalf("merger_agent_id = %q, want the asking task's agent %q", got.MergerAgentID, merger)
	}
	for _, want := range []string{f.author, second} {
		if !slices.Contains(got.AuthorAgentIDs, want) {
			t.Fatalf("author_agent_ids = %v, want it to hold %s", got.AuthorAgentIDs, want)
		}
	}
	if slices.Contains(got.AuthorAgentIDs, merger) || slices.Contains(got.AuthorAgentIDs, f.reviewer) {
		t.Fatalf("author_agent_ids = %v, must exclude the merger %s and the reviewer %s", got.AuthorAgentIDs, merger, f.reviewer)
	}

	// A merger run with no recorded step counts as an author (fail closed).
	bare := createHandlerTestAgent(t, "pr-authors-merger-no-role", nil)
	bareTask := createHandlerTestTaskForAgentOnIssue(t, bare, f.issueID)
	testutil.Call(t, testHandler.GetDaemonTaskPRAuthors, prAuthorsRequest(bareTask, f.query("acme/widget", signersTestHead, ""))).Want(http.StatusOK).JSON(&got)
	if !slices.Contains(got.AuthorAgentIDs, bare) {
		t.Fatalf("author_agent_ids = %v, want a run with no workflow step to count as authorship", got.AuthorAgentIDs)
	}
}

func TestDaemonTaskPRAuthorsRefusals(t *testing.T) {
	f := newSignersFixture(t, true)
	merger := createHandlerTestAgent(t, "pr-authors-merger-2", nil)
	mergerTask := createHandlerTestTaskForAgentOnIssue(t, merger, f.issueID)
	call := func(task string, q url.Values) *testutil.Response {
		return testutil.Call(t, testHandler.GetDaemonTaskPRAuthors, prAuthorsRequest(task, q))
	}
	call(mergerTask, f.query("not-a-repo", signersTestHead, "")).Want(http.StatusBadRequest)
	call(mergerTask, f.query("acme/widget", "abc", "")).Want(http.StatusBadRequest)
	call(mergerTask, url.Values{"repo": {"acme/widget"}, "pr": {"0"}, "head": {signersTestHead}}).Want(http.StatusBadRequest)
	call(mergerTask, url.Values{"repo": {"acme/widget"}, "pr": {strconv.Itoa(f.prNumber + 1)}, "head": {signersTestHead}}).Want(http.StatusNotFound)

	// A stale snapshot: the server stores another head than the one asked about.
	newHead := "abcdefabcd" + signersTestHead[10:]
	call(mergerTask, f.query("acme/widget", newHead, "")).Want(http.StatusConflict)

	// A task whose issue is not linked to the PR reads nothing.
	other := newSignersFixture(t, false)
	otherTask := createHandlerTestTaskForAgentOnIssue(t, merger, other.issueID)
	call(otherTask, other.query("acme/widget", signersTestHead, "")).Want(http.StatusConflict)
}
