package handler

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func prAuthorsRequest(taskID string, q url.Values) *http.Request {
	return withURLParam(newOwnerDaemonRequest("GET", "/api/daemon/tasks/"+taskID+"/pr-authors?"+q.Encode(), nil), "taskId", taskID)
}

// The broker's merge guard reads who wrote the head, and which agent is asking,
// for a PR linked to the asking task's own issue.
func TestDaemonTaskPRAuthorsReturnsAuthorsAndMergerAgent(t *testing.T) {
	f := newSignersFixture(t, true)
	f.pass(t, time.Now().Add(-time.Hour))
	merger := createHandlerTestAgent(t, "pr-authors-merger", nil)
	mergerTask := createHandlerTestTaskForAgentOnIssue(t, merger, f.issueID)

	var got daemonPRAuthorsResponse
	testutil.Call(t, testHandler.GetDaemonTaskPRAuthors, prAuthorsRequest(mergerTask, f.query("acme/widget", signersTestHead, ""))).Want(http.StatusOK).JSON(&got)
	if got.MergerAgentID != merger {
		t.Fatalf("merger_agent_id = %q, want the asking task's agent %q", got.MergerAgentID, merger)
	}
	if len(got.AuthorAgentIDs) == 0 || got.AuthorAgentIDs[0] != f.author {
		t.Fatalf("author_agent_ids = %v, want the PR author %s", got.AuthorAgentIDs, f.author)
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

	// A task whose issue is not linked to the PR reads nothing.
	other := newSignersFixture(t, false)
	otherTask := createHandlerTestTaskForAgentOnIssue(t, merger, other.issueID)
	call(otherTask, other.query("acme/widget", signersTestHead, "")).Want(http.StatusConflict)
}
