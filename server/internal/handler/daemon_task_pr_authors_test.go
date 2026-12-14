package handler

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/reviewindependence"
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

	// A task whose own issue is not linked to the PR reads nothing, even for a
	// PR that exists. Only an unlinked issue and its task are seeded here: a second
	// fixture would repeat the fixed agent names the workspace keeps unique.
	unlinkedIssue := dbfx.Issue(t, "pr authors unlinked issue")
	unlinkedTask := createHandlerTestTaskForAgentOnIssue(t, merger, unlinkedIssue)
	call(unlinkedTask, f.query("acme/widget", signersTestHead, "")).Want(http.StatusConflict)
}

// With review_independence commit identities configured and stored for the
// head, the signers' author IDs hold only the PR opener, so a second agent that
// continued the branch is missing from them. The route adds every work-step
// writer on top, so the merging run is still refused when it is one of them
// and the set is complete when it is not.
func TestDaemonTaskPRAuthorsCommitIdentitiesStillIncludeEveryWriter(t *testing.T) {
	f := newSignersFixture(t, true)
	f.pass(t, time.Now().Add(-time.Hour))
	second := createHandlerTestAgent(t, "pr-authors-ci-second-writer", nil)
	secondTask := createHandlerTestTaskForAgentOnIssue(t, second, f.issueID)
	prAuthorsRoleRow(t, f.issueID, secondTask, "agent", "in_progress")
	merger := createHandlerTestAgent(t, "pr-authors-ci-merger", nil)
	mergerTask := createHandlerTestTaskForAgentOnIssue(t, merger, f.issueID)
	prAuthorsRoleRow(t, f.issueID, mergerTask, "agent", "in_review")

	// Commit identities decide the lab set, and the head's commits are stored.
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('review_independence',
		jsonb_build_object('attribute','team','rule','reviewer_value_not_in_author_values',
			'agent_values','{"unused-provider/*":"z"}'::jsonb,
			'commit_identities','{"vendor-x.example":"x","vendor-y.example":"y"}'::jsonb)) WHERE id = $1`, testWorkspaceID)
	stored, err := json.Marshal(reviewindependence.NewStoredCommits(signersTestHead, []reviewindependence.PRCommit{
		{SHA: "1111111111111111", AuthorEmail: "a@vendor-x.example", CommitterEmail: "a@vendor-x.example"},
		{SHA: "2222222222222222", AuthorEmail: "b@vendor-y.example", CommitterEmail: "b@vendor-y.example"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, `UPDATE github_pull_request SET commit_identities = $4::jsonb WHERE workspace_id = $1 AND repo_owner = 'acme' AND repo_name = 'widget' AND pr_number = $2 AND head_sha = $3`,
		testWorkspaceID, f.prNumber, signersTestHead, string(stored))

	// The signers read alone shows the gap this route closes: commit identities
	// leave only the opener among the author agent IDs.
	var signers signersTestBody
	getSigners(t, memberSignersRequest(f.query("acme/widget", signersTestHead, f.issueID))).Want(http.StatusOK).JSON(&signers)
	if signers.AuthorSource != "commit_identities" || slices.Contains(signers.AuthorAgentIDs, second) {
		t.Fatalf("signers: source %q ids %v, want commit_identities with the second writer missing", signers.AuthorSource, signers.AuthorAgentIDs)
	}

	var got daemonPRAuthorsResponse
	testutil.Call(t, testHandler.GetDaemonTaskPRAuthors, prAuthorsRequest(mergerTask, f.query("acme/widget", signersTestHead, ""))).Want(http.StatusOK).JSON(&got)
	if got.AuthorSource != "commit_identities" {
		t.Fatalf("author_source = %q, want commit_identities", got.AuthorSource)
	}
	wantIDs := []string{f.author, second}
	slices.Sort(wantIDs)
	if !slices.Equal(got.AuthorAgentIDs, wantIDs) {
		t.Fatalf("author_agent_ids = %v, want exactly the opener and the second writer %v (reviewer %s and merger %s excluded)", got.AuthorAgentIDs, wantIDs, f.reviewer, merger)
	}
	if got.MergerAgentID != merger {
		t.Fatalf("merger_agent_id = %q, want %q", got.MergerAgentID, merger)
	}

	// The second writer asking to merge finds itself in the set.
	testutil.Call(t, testHandler.GetDaemonTaskPRAuthors, prAuthorsRequest(secondTask, f.query("acme/widget", signersTestHead, ""))).Want(http.StatusOK).JSON(&got)
	if got.MergerAgentID != second || !slices.Contains(got.AuthorAgentIDs, second) {
		t.Fatalf("merger %q, ids %v: the second writer must appear among the authors it would merge", got.MergerAgentID, got.AuthorAgentIDs)
	}
}
