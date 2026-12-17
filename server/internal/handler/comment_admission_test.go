package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/stagequeue"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// postMentionComment posts an agent mention through the HTTP handler and
// returns the decoded response, so trigger_outcomes is read where a client reads it.
func postMentionComment(t *testing.T, issueID, agentID, authorAgentID string) CommentResponse {
	t.Helper()
	content := fmt.Sprintf("[@Agent](mention://agent/%s) please take a look", agentID)
	w := httptest.NewRecorder()
	r := withURLParam(newRequest(http.MethodPost, "/api/issues/"+issueID+"/comments", map[string]any{"content": content}), "id", issueID)
	if authorAgentID != "" {
		r.Header.Set("X-Agent-ID", authorAgentID)
		r.Header.Set("X-Task-ID", createAgentCommentTaskForPolicyTest(t, authorAgentID, issueID))
	}
	testHandler.CreateComment(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("CreateComment: want 201, got %d: %s", w.Code, w.Body.String())
	}
	var resp CommentResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode comment: %v", err)
	}
	return resp
}

// TestCreateComment_StageQueueFullMentionReportsTypedReason (CHE-4010): the
// incident path over HTTP. A mention whose enqueue is refused by a full review
// stage is already queued server-side (CHE-7011), so it answers deferred +
// stage_queue_full, never blocked or internal_error.
func TestCreateComment_StageQueueFullMentionReportsTypedReason(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	seedTestCatalog(t)
	agentID := seededReadyAgentID(t)
	reviewerFull(t, agentID, stagequeue.DefaultLimits().For(stagequeue.StageReview))
	issueID := dbfx.Issue(t, "stage full mention", testutil.Cols{
		"status": "agent_review", "assignee_type": "agent", "assignee_id": agentID,
	})
	linkOpenPR(t, issueID, "now()")
	logs := captureWarnings(t)

	// An agent's mention is derived, not named, so the stage queue judges it.
	resp := postMentionComment(t, issueID, agentID, createHandlerTestAgent(t, "Stage Full Author", nil))

	got := findCommentOutcome(t, resp.TriggerOutcomes, agentID)
	if got.Status != DispatchDeferred || got.ReasonCode != ReasonStageQueueFull {
		t.Errorf("outcome = %+v, want deferred/stage_queue_full", got)
	}
	if strings.Contains(logs.String(), "internal_error") {
		t.Errorf("a typed refusal must not log internal_error; logs:\n%s", logs.String())
	}
}

// TestCreateComment_EnqueueFailureLogsIds (CHE-4010): an unclassified enqueue
// error answers internal_error over HTTP, and the warning names the issue,
// comment and target so the cause is readable without the reason code.
func TestCreateComment_EnqueueFailureLogsIds(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	agentID := createHandlerTestAgent(t, "Enqueue Failure Agent", nil)
	issueID := createCommentTriggerPreviewIssue(t, "enqueue failure mention", "", "")
	logs := captureWarnings(t)
	prev := testHandler.TaskService.Queries
	testHandler.TaskService.Queries = db.New(failQueryDBTX{DBTX: testPool, failOn: "-- name: GetAgent :one", err: errors.New("forced db failure")})
	t.Cleanup(func() { testHandler.TaskService.Queries = prev })

	resp := postMentionComment(t, issueID, agentID, "")

	got := findCommentOutcome(t, resp.TriggerOutcomes, agentID)
	if got.Status != DispatchBlocked || got.ReasonCode != ReasonInternalError {
		t.Fatalf("outcome = %+v, want blocked/internal_error", got)
	}
	out := logs.String()
	for _, want := range []string{
		"level=WARN",
		"comment admission reported internal_error",
		"issue_id=" + issueID,
		"comment_id=" + resp.ID,
		"target_type=agent",
		"target_id=" + agentID,
		"forced db failure",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("warning missing %q; logs:\n%s", want, out)
		}
	}
}

// TestCreateComment_TriageIssueMentionReportsTypedReason (CHE-4012): an agent
// mention on an issue in Triage answers blocked + issue_in_triage over HTTP.
func TestCreateComment_TriageIssueMentionReportsTypedReason(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	agentID := createHandlerTestAgent(t, "Triage Mention Agent", nil)
	issueID := createCommentTriggerPreviewIssue(t, "triage mention", "", "")
	dbfx.Exec(t, `UPDATE issue SET triage_state = 'pending' WHERE id = $1`, issueID)

	resp := postMentionComment(t, issueID, agentID, createHandlerTestAgent(t, "Triage Author", nil))

	got := findCommentOutcome(t, resp.TriggerOutcomes, agentID)
	if got.Status != DispatchBlocked || got.ReasonCode != ReasonIssueInTriage {
		t.Errorf("outcome = %+v, want blocked/issue_in_triage", got)
	}
}

// TestCommentEnqueueFailureReasonTypesDispatchRefusals (CHE-4012): a refused
// enqueue is not an internal fault. The stage queue, the run budget and triage
// refusals keep the typed reason the rerun path already reports; only an
// unknown error stays internal_error.
func TestCommentEnqueueFailureReasonTypesDispatchRefusals(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want DispatchReasonCode
	}{
		{"stage queue full", service.ErrStageQueueFull, ReasonStageQueueFull},
		{"stage queue full, wrapped", fmt.Errorf("enqueue: %w", service.ErrStageQueueFull), ReasonStageQueueFull},
		{"run budget exhausted", service.ErrRunBudgetExhausted, ReasonRunBudgetExhausted},
		{"issue in triage", service.ErrIssueInTriage, ReasonIssueInTriage},
		{"issue has blockers", service.ErrIssueHasBlockers, ReasonIssueHasBlockers},
		{"issue has blockers, wrapped", fmt.Errorf("enqueue: %w", service.ErrIssueHasBlockers), ReasonIssueHasBlockers},
		{"rate limited", service.ErrCommentTriggerRateLimited, ReasonCommentTriggerRateLimited},
		{"attribution fail-closed", service.ErrAttributionFailClosed, ReasonAttributionBlocked},
		{"unknown error stays internal", errors.New("db down"), ReasonInternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := commentEnqueueFailureReason(tc.err); got != tc.want {
				t.Errorf("commentEnqueueFailureReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func failQueries(t *testing.T, failSQL string) {
	t.Helper()
	prev := testHandler.Queries
	testHandler.Queries = db.New(failQueryDBTX{DBTX: testPool, failOn: failSQL, err: errors.New("forced db failure")})
	t.Cleanup(func() { testHandler.Queries = prev })
}

// TestCommentAdmissionInternalErrorBranchesLog (CHE-4012): every comment
// admission branch that reports internal_error writes one warning with the ids
// and a branch name, so the reason code never needs the error text.
func TestCommentAdmissionInternalErrorBranchesLog(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	cases := []struct {
		name       string
		failSQL    string
		content    func(fx squadCommentTriggerFixture) string
		wantBranch string
	}{
		{
			name:       "agent mention pending-task check",
			failSQL:    "FROM agent_task_queue",
			content:    func(fx squadCommentTriggerFixture) string { return "[@Worker](mention://agent/" + fx.OtherID + ") go" },
			wantBranch: "agent_mention_pending_check",
		},
		{
			name:       "squad mention pending-task check",
			failSQL:    "FROM agent_task_queue",
			content:    func(fx squadCommentTriggerFixture) string { return "[@Squad](mention://squad/" + fx.SquadID + ") go" },
			wantBranch: "squad_mention_pending_check",
		},
		{
			name:       "project activity check",
			failSQL:    "FROM issue\nWHERE id = $1",
			content:    func(fx squadCommentTriggerFixture) string { return "[@Worker](mention://agent/" + fx.OtherID + ") go" },
			wantBranch: "project_active_check",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newSquadCommentTriggerFixture(t)
			commentID := insertDupRaceComment(t, uuidToString(fx.Issue.ID), "admission probe", "1 minute")
			opts := commentTriggerComputeOptions{ExcludeTriggerCommentID: util.MustParseUUID(commentID), ThreadCommentID: util.MustParseUUID(commentID)}
			logs := captureWarnings(t)
			failQueries(t, tc.failSQL)

			_, targets := testHandler.computeCommentAgentTriggers(context.Background(), fx.Issue, tc.content(fx), nil, "member", testUserID, opts)

			if len(targets) != 1 || targets[0].ReasonCode != ReasonInternalError {
				t.Fatalf("targets = %+v, want one internal_error target", targets)
			}
			out := logs.String()
			for _, want := range []string{
				"level=WARN",
				"issue_id=" + uuidToString(fx.Issue.ID),
				"comment_id=" + commentID,
				"target_type=",
				"target_id=",
				"branch=" + tc.wantBranch,
				"forced db failure",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("warning missing %q; logs:\n%s", want, out)
				}
			}
			if n := strings.Count(out, "branch="+tc.wantBranch); n != 1 {
				t.Errorf("branch %s logged %d times, want 1; logs:\n%s", tc.wantBranch, n, out)
			}
		})
	}
}

// TestCommentIssueAssigneeEnqueueRaceCoalescesWithoutLeaking is the CHE-524
// admission-boundary regression for the plain (non-squad) issue_assignee
// comment-trigger source. enqueueSingleCommentTrigger's EnqueueTaskForIssue
// branch used to log every enqueue failure — including the benign
// ErrDuplicatePendingTask coalesce race — through a bare slog.Warn instead of
// logCommentEnqueueFailure, unlike every other source in the same switch
// (squad leader, mention agent, thread parent/conversation). A concurrent
// sibling task for the SAME (issue, agent) pending slot must fold the losing
// comment into the winner (coalesced), not surface a raw constraint-name
// warning.
func TestCommentIssueAssigneeEnqueueRaceCoalescesWithoutLeaking(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentID, issueID, _ := dupRaceFixture(t, "dup-race-issue-assignee", 999411)
	agentUUID := util.MustParseUUID(agentID)
	issue, err := testHandler.Queries.GetIssue(ctx, util.MustParseUUID(issueID))
	if err != nil {
		t.Fatalf("load issue: %v", err)
	}
	agent, err := testHandler.Queries.GetAgent(ctx, agentUUID)
	if err != nil {
		t.Fatalf("load agent: %v", err)
	}

	winnerCommentID := insertDupRaceComment(t, issueID, "first assignee-routed instruction", "6 minutes")
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(ctx, issue, util.MustParseUUID(winnerCommentID)); err != nil {
		t.Fatalf("enqueue winning task: %v", err)
	}
	loserCommentID := insertDupRaceComment(t, issueID, "second distinct assignee-routed instruction", "1 minute")

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	trigger := commentAgentTrigger{Agent: agent, Source: commentTriggerSourceIssueAssignee}
	results := testHandler.enqueueCommentAgentTriggers(ctx, issue, util.MustParseUUID(loserCommentID), []commentAgentTrigger{trigger})

	if res := results[agentID]; res.status != DispatchCoalesced {
		t.Fatalf("issue-assignee race: got status %q reason %q, want coalesced", res.status, res.reason)
	}
	if !commentCovered(t, issueID, agentID, loserCommentID, "queued") {
		t.Fatal("losing comment was NOT folded into the queued winner — its instruction would be dropped")
	}
	if n := pendingTaskCountForAgentIssue(t, issueID, agentID); n != 1 {
		t.Fatalf("pending task count = %d, want exactly 1", n)
	}
	for _, leak := range []string{"idx_one_pending_task_per_issue_agent", "level=WARN", "level=ERROR"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("benign issue-assignee enqueue race leaked %q into logs:\n%s", leak, logs.String())
		}
	}
}

// TestCommentIssueAssigneeAdmissionIdentity proves the plain issue-assignee
// comment trigger admits exactly the executing agent named by the issue's
// assignment, distinct per issue — the identity half of the admission
// boundary, independent of the duplicate/race handling above.
func TestCommentIssueAssigneeAdmissionIdentity(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentA, issueA, _ := dupRaceFixture(t, "admission-identity-a", 999412)
	agentB, issueB, _ := dupRaceFixture(t, "admission-identity-b", 999413)

	issueAObj, err := testHandler.Queries.GetIssue(ctx, util.MustParseUUID(issueA))
	if err != nil {
		t.Fatalf("load issue A: %v", err)
	}
	agentAObj, err := testHandler.Queries.GetAgent(ctx, util.MustParseUUID(agentA))
	if err != nil {
		t.Fatalf("load agent A: %v", err)
	}

	commentID := insertDupRaceComment(t, issueA, "route to A's assignee only", "1 minute")
	trigger := commentAgentTrigger{Agent: agentAObj, Source: commentTriggerSourceIssueAssignee}
	results := testHandler.enqueueCommentAgentTriggers(ctx, issueAObj, util.MustParseUUID(commentID), []commentAgentTrigger{trigger})

	if res := results[agentA]; res.status != DispatchQueued {
		t.Fatalf("issue A admission: got status %q reason %q, want queued", res.status, res.reason)
	}
	if n := pendingTaskCountForAgentIssue(t, issueA, agentA); n != 1 {
		t.Fatalf("issue A pending count = %d, want 1", n)
	}
	if n := pendingTaskCountForAgentIssue(t, issueB, agentB); n != 0 {
		t.Fatalf("unrelated issue B pending count = %d, want 0 — admission must not cross issues", n)
	}
}

// TestCommentIssueAssigneeEditExcludedFromOwnTrigger proves an edit to the
// non-squad issue-assignee trigger comment itself is excluded when recomputing
// triggers for the edited content (ExcludeTriggerCommentID), matching the
// mention-source edit-exclusion behavior already covered for
// commentTriggerSourceMentionAgent.
func TestCommentIssueAssigneeEditExcludedFromOwnTrigger(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	assigneeID := createHandlerTestAgent(t, "Issue Assignee Edit Exclusion", nil)
	issueID := createCommentTriggerPreviewIssue(t, "issue-assignee edit exclusion", "agent", assigneeID)

	commentID := postCommentForTriggerPreviewTest(t, issueID, map[string]any{
		"content": "please take a look",
	})
	if got := countQueuedCommentTriggerTasks(t, issueID, assigneeID); got != 1 {
		t.Fatalf("initial comment queued tasks = %d, want 1", got)
	}

	// Editing the SAME comment must not re-trigger a second admitted task for
	// the identical (issue, agent) pending slot — it folds/coalesces instead.
	w := httptest.NewRecorder()
	req := newRequest(http.MethodPut, "/api/comments/"+commentID, map[string]any{
		"content": "please take a look (edited)",
	})
	req = withURLParam(req, "commentId", commentID)
	testHandler.UpdateComment(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateComment: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	if got := pendingTaskCountForAgentIssue(t, issueID, assigneeID); got != 1 {
		t.Fatalf("pending tasks after edit = %d, want exactly 1 (no duplicate admission)", got)
	}
}

// TestCommentIssueAssigneeCancellationRequeuesSurvivor proves deleting the
// non-squad issue-assignee trigger comment cancels the task it solely covered
// and requeues coverage for the surviving coalesced comment, mirroring the
// mention-source cancellation behavior already covered by
// TestDeleteComment_RequeuesSurvivingCoalescedBatch. A regression that leaves
// the cancelled task in place, or drops the survivor instead of requeuing it,
// must fail this test.
func TestCommentIssueAssigneeCancellationRequeuesSurvivor(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	assigneeID := createHandlerTestAgent(t, "Issue Assignee Cancellation", nil)
	issueID := createCommentTriggerPreviewIssue(t, "issue-assignee cancellation", "agent", assigneeID)

	survivorCommentID := postCommentForTriggerPreviewTest(t, issueID, map[string]any{
		"content": "first instruction",
	})
	if got := countQueuedCommentTriggerTasks(t, issueID, assigneeID); got != 1 {
		t.Fatalf("initial comment queued tasks = %d, want 1", got)
	}

	// A second comment on the same thread coalesces into the same pending
	// slot, becoming the new trigger while the first survives as coalesced.
	triggerCommentID := postCommentForTriggerPreviewTest(t, issueID, map[string]any{
		"content":   "second instruction",
		"parent_id": survivorCommentID,
	})
	if n := pendingTaskCountForAgentIssue(t, issueID, assigneeID); n != 1 {
		t.Fatalf("pending tasks after coalescing comment = %d, want exactly 1", n)
	}
	if !commentCovered(t, issueID, assigneeID, triggerCommentID, "queued") {
		t.Fatal("second comment must become the trigger of the queued task")
	}

	w := httptest.NewRecorder()
	req := newRequest(http.MethodDelete, "/api/comments/"+triggerCommentID, nil)
	req = withURLParam(req, "commentId", triggerCommentID)
	testHandler.DeleteComment(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("DeleteComment: expected 204, got %d: %s", w.Code, w.Body.String())
	}

	var deletedCount int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM comment WHERE id = $1`, triggerCommentID).Scan(&deletedCount); err != nil {
		t.Fatalf("check deleted comment: %v", err)
	}
	if deletedCount != 0 {
		t.Fatalf("deleted trigger comment still exists")
	}

	if n := pendingTaskCountForAgentIssue(t, issueID, assigneeID); n != 1 {
		t.Fatalf("pending tasks after cancelling trigger = %d, want exactly 1 (survivor requeued)", n)
	}
	if !commentCovered(t, issueID, assigneeID, survivorCommentID, "queued") {
		t.Fatal("surviving coalesced comment was not requeued as the new trigger — coverage dropped")
	}
}

// CHE-5421: an unmentioned member reply in a thread wakes the agent that wrote
// the newest agent comment in that thread, not the author of the thread root.
func TestUnmentionedMemberReplyWakesLastAgentInThread_CHE5421(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, false)
	ctx := context.Background()
	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)

	rootID := dbfx.Comment(t, issueID, "root by agent A", testutil.Cols{"author_type": "agent", "author_id": fx.LeaderID})
	dbfx.Comment(t, issueID, "later by agent B", testutil.Cols{
		"author_type": "agent", "author_id": fx.OtherID, "parent_id": rootID,
	})
	root, err := testHandler.Queries.GetComment(ctx, parseUUID(rootID))
	if err != nil {
		t.Fatal(err)
	}

	triggers, _ := testHandler.computeCommentAgentTriggers(ctx, fx.Issue, "A", &root, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
	if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != fx.OtherID {
		t.Fatalf("triggers = %+v, want exactly agent B (%s)", triggers, fx.OtherID)
	}
}

// With no agent comment other than the root author's, today's rule still holds.
func TestUnmentionedMemberReplyRootAgentOnly_CHE5421(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, false)
	ctx := context.Background()
	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)

	rootID := dbfx.Comment(t, issueID, "root by agent A", testutil.Cols{"author_type": "agent", "author_id": fx.LeaderID})
	dbfx.Comment(t, issueID, "member reply", testutil.Cols{"author_type": "member", "author_id": testUserID, "parent_id": rootID})
	root, err := testHandler.Queries.GetComment(ctx, parseUUID(rootID))
	if err != nil {
		t.Fatal(err)
	}
	triggers, _ := testHandler.computeCommentAgentTriggers(ctx, fx.Issue, "follow-up", &root, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
	if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != fx.LeaderID {
		t.Fatalf("triggers = %+v, want root author", triggers)
	}
}

// A recompute of an earlier member reply must not see agent comments posted
// after it, or the routed agent changes and a completed run gets a follow-up.
func TestRecomputeMemberReplyIgnoresLaterAgentComments_CHE5421(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, false)
	ctx := context.Background()
	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)

	rootID := dbfx.Comment(t, issueID, "root by agent A", testutil.Cols{"author_type": "agent", "author_id": fx.LeaderID})
	replyID := dbfx.Comment(t, issueID, "member reply M", testutil.Cols{"author_type": "member", "author_id": testUserID, "parent_id": rootID})
	dbfx.Comment(t, issueID, "later by agent B", testutil.Cols{"author_type": "agent", "author_id": fx.OtherID, "parent_id": rootID})
	root, err := testHandler.Queries.GetComment(ctx, parseUUID(rootID))
	if err != nil {
		t.Fatal(err)
	}

	triggers, _ := testHandler.computeCommentAgentTriggers(ctx, fx.Issue, "M", &root, "member", testUserID, commentTriggerComputeOptions{
		ExcludeTriggerCommentID: parseUUID(replyID), OriginatorUserID: testUserID,
	})
	if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != fx.LeaderID {
		t.Fatalf("triggers = %+v, want agent A (%s), who spoke before M", triggers, fx.LeaderID)
	}
}

// CHE-11109: while Run 1 is running for (issue, agent) at a PR head, a burst
// of a direct status-transition enqueue plus two root comment threads (Thread A
// and Thread B) at the same head must coalesce into at most 1 queued follow-up
// task without dropping any thread's obligation or losing TEN-356 head isolation.

func claimNextWithCaps(t *testing.T, runtimeID, caps string) *daemon.Task {
	t.Helper()
	request := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil), "runtimeId", runtimeID)
	if caps != "" {
		request.Header.Set("X-Client-Capabilities", caps)
	}
	var response struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, request).Want(http.StatusOK).JSON(&response)
	if response.Task == nil {
		return nil
	}
	raw, err := json.Marshal(response.Task)
	if err != nil {
		t.Fatal(err)
	}
	var task daemon.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		t.Fatal(err)
	}
	return &task
}

func TestBurstDirectAndCrossThreadCommentsCoalesceBehindActiveRun_CHE11109(t *testing.T) {
	const stepCaps = protocol.DaemonCapabilityCoalescedCommentsV1 + "," + protocol.DaemonCapabilityStepCoalescedCommentsV1

	for _, order := range []string{"direct_then_threads", "threads_then_direct"} {
		t.Run(order, func(t *testing.T) {
			s := newStepProject(t, "che11109 "+order)
			prNum := int32(1110901)
			if order == "threads_then_direct" {
				prNum = 1110902
			}
			linkPR(t, s.issueID, prNum, "che11109-head-same")

			// Seed Run 1 as currently running for (issue, agent) at the same PR head.
			runningRoot := dbfx.Comment(t, s.issueID, "initial running thread")
			runningID := dbfx.Task(t, s.agentID, testutil.Cols{
				"runtime_id":            s.runtime,
				"issue_id":              s.issueID,
				"trigger_comment_id":    runningRoot,
				"delivered_comment_ids": testutil.Raw("ARRAY['" + runningRoot + "'::uuid]"),
				"status":                "running",
				"started_at":            testutil.Raw("now()"),
				"context":               testutil.Raw(`'{"head_sha":"che11109-head-same"}'::jsonb`),
			})

			var rootA, rootB string
			switch order {
			case "direct_then_threads":
				s.moveIn(t, false)
				rootA = postIssueComment(t, s.issueID, s.mention("thread A obligation"), "")
				rootB = postIssueComment(t, s.issueID, s.mention("thread B obligation"), "")
			case "threads_then_direct":
				rootA = postIssueComment(t, s.issueID, s.mention("thread A obligation"), "")
				rootB = postIssueComment(t, s.issueID, s.mention("thread B obligation"), "")
				s.moveIn(t, false)
			}

			// Exactly 1 queued follow-up task must exist behind the running task.
			queued := s.tasks(t, "queued")
			if len(queued) != 1 {
				t.Fatalf("queued follow-up tasks = %d, want 1", len(queued))
			}
			followUp := queued[0]
			if uuidToString(followUp.ID) != s.stepID {
				t.Fatalf("surviving queued task = %s, want step task %s", uuidToString(followUp.ID), s.stepID)
			}
			if followUp.TriggerCommentID.Valid {
				t.Fatalf("step run trigger_comment_id was overwritten with %s", uuidToString(followUp.TriggerCommentID))
			}
			planned := coalescedIDs(followUp)
			if !slices.Contains(planned, rootA) || !slices.Contains(planned, rootB) {
				t.Fatalf("queued step run coalesced_comment_ids = %v, want both rootA (%s) and rootB (%s)", planned, rootA, rootB)
			}

			// Finish Run 1 and claim the single coalesced follow-up with step-coalesced capability.
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, runningID)
			claimed := claimNextWithCaps(t, s.runtime, stepCaps)
			if claimed == nil {
				t.Fatal("expected to claim the coalesced follow-up step run")
			}
			if claimed.ID != s.stepID {
				t.Fatalf("claimed task = %s, want %s", claimed.ID, s.stepID)
			}

			// delivered_comment_ids must receipt both Thread A and Thread B.
			delivered := uuidsToStrings(s.task(t, s.stepID).DeliveredCommentIds)
			if !slices.Contains(delivered, rootA) || !slices.Contains(delivered, rootB) {
				t.Fatalf("delivered_comment_ids = %v, want both rootA (%s) and rootB (%s)", delivered, rootA, rootB)
			}

			// Prompt must keep the step workflow block AND include both threads with reply targets.
			prompt := daemon.BuildPrompt(*claimed, "codex")
			for _, want := range []string{
				"[Project workflow]",
				"thread A obligation",
				"thread B obligation",
				"--parent " + rootA,
				"--parent " + rootB,
			} {
				if !strings.Contains(prompt, want) {
					t.Fatalf("claimed follow-up prompt missing %q:\n%s", want, prompt)
				}
			}

			// Complete the follow-up; no second queued run should exist.
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, s.stepID)
			if extra := claimNextWithCaps(t, s.runtime, stepCaps); extra != nil {
				t.Fatalf("unexpected second follow-up run claimed: %+v", extra)
			}
		})
	}
}

func TestStepCoalescedLegacyDaemonDefersToReconcile_CHE11109(t *testing.T) {
	s := newStepProject(t, "che11109 legacy daemon")
	s.moveIn(t, false)
	rootA := postIssueComment(t, s.issueID, s.mention("legacy thread A"), "")
	rootB := postIssueComment(t, s.issueID, s.mention("legacy thread B"), "")

	// Still only 1 queued task while waiting.
	if queued := s.tasks(t, "queued"); len(queued) != 1 {
		t.Fatalf("queued tasks = %d, want 1", len(queued))
	}

	// Legacy daemon claims WITHOUT step-coalesced-comments-v1: coalesced comments
	// must NOT be marked delivered so completion reconcile replays them safely.
	step := claimNextWithCaps(t, s.runtime, "coalesced-comments-v1")
	if step == nil || step.ID != s.stepID {
		t.Fatalf("claimed = %+v, want step %s", step, s.stepID)
	}
	if len(step.CoalescedComments) != 0 {
		t.Fatalf("legacy daemon received %d coalesced comments on step run, want 0", len(step.CoalescedComments))
	}
	delivered := uuidsToStrings(s.task(t, s.stepID).DeliveredCommentIds)
	if slices.Contains(delivered, rootA) || slices.Contains(delivered, rootB) {
		t.Fatalf("legacy claim receipted coalesced comments as delivered: %v", delivered)
	}

	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, s.stepID)
	completed := s.task(t, s.stepID)
	testHandler.reconcileCommentsOnCompletion(context.Background(), &completed)

	queued := s.tasks(t, "queued")
	if len(queued) != 1 {
		t.Fatalf("after legacy completion reconcile, queued tasks = %d, want 1 coalesced replay", len(queued))
	}
	covered := append(coalescedIDs(queued[0]), uuidToString(queued[0].TriggerCommentID))
	if !slices.Contains(covered, rootA) || !slices.Contains(covered, rootB) {
		t.Fatalf("replayed follow-up covered %v, want both %s and %s", covered, rootA, rootB)
	}
}

func TestDifferentHeadReviewRemainsIsolated_TEN356_CHE11109(t *testing.T) {
	s := newStepProject(t, "che11109 ten356")
	linkPR(t, s.issueID, 1110903, "che11109-head-v1")

	s.moveIn(t, false)
	beforeStep := s.task(t, s.stepID)
	if len(beforeStep.CoalescedCommentIds) != 0 {
		t.Fatalf("initial step coalesced = %v, want empty", coalescedIDs(beforeStep))
	}

	// Advance PR head to v2 (TEN-356).
	dbfx.Exec(t, `
		UPDATE github_pull_request SET head_sha = 'che11109-head-v2'
		WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)
	`, s.issueID)

	rootV2 := postIssueComment(t, s.issueID, s.mention("review new head v2"), "")

	// New-head comment must NOT fold into old-head step run.
	afterStep := s.task(t, s.stepID)
	if slices.Contains(coalescedIDs(afterStep), rootV2) {
		t.Fatalf("old-head step run absorbed new-head comment %s (TEN-356 violation)", rootV2)
	}
	if queued := s.tasks(t, "queued"); len(queued) != 2 {
		t.Fatalf("queued tasks across two distinct heads = %d, want 2 (1 per head)", len(queued))
	}
}

func TestDeleteCoalescedSideCommentPreservesQueuedStepRun_CHE11109(t *testing.T) {
	s := newStepProject(t, "che11109 delete side comment")
	s.moveIn(t, false)
	rootA := postIssueComment(t, s.issueID, s.mention("keep this thread"), "")
	rootB := postIssueComment(t, s.issueID, s.mention("delete this thread"), "")

	delReq := withURLParam(newRequest(http.MethodDelete, "/api/comments/"+rootB, nil), "commentId", rootB)
	testutil.Call(t, testHandler.DeleteComment, delReq).Want(http.StatusNoContent)

	step := s.task(t, s.stepID)
	if step.Status != "queued" {
		t.Fatalf("step run status after deleting coalesced side comment = %s, want queued", step.Status)
	}
	planned := coalescedIDs(step)
	if !slices.Contains(planned, rootA) || slices.Contains(planned, rootB) {
		t.Fatalf("step run coalesced_comment_ids = %v, want [%s] without deleted %s", planned, rootA, rootB)
	}
}

func TestEditAndDeleteCoalescedSideCommentPreservesClaimedStepRun_CHE11109(t *testing.T) {
	const stepCaps = protocol.DaemonCapabilityCoalescedCommentsV1 + "," + protocol.DaemonCapabilityStepCoalescedCommentsV1

	for _, withHandoff := range []bool{false, true} {
		name := "assignment"
		if withHandoff {
			name = "status_handoff"
		}
		t.Run(name, func(t *testing.T) {
			s := newStepProject(t, "che11109 running side comment "+name)
			s.moveIn(t, withHandoff)
			rootA := postIssueComment(t, s.issueID, s.mention("side comment to edit"), "")
			rootB := postIssueComment(t, s.issueID, s.mention("side comment to delete"), "")

			claimed := claimNextWithCaps(t, s.runtime, stepCaps)
			if claimed == nil || claimed.ID != s.stepID {
				t.Fatalf("claimed = %+v, want step run %s", claimed, s.stepID)
			}
			if _, err := testHandler.TaskService.StartTask(context.Background(), parseUUID(s.stepID)); err != nil {
				t.Fatalf("start claimed step run: %v", err)
			}

			editReq := withURLParam(newRequest(http.MethodPut, "/api/comments/"+rootA, map[string]any{
				"content": s.mention("edited side comment"),
			}), "commentId", rootA)
			testutil.Call(t, testHandler.UpdateComment, editReq).Want(http.StatusOK)

			if got := s.task(t, s.stepID).Status; got != "running" {
				t.Fatalf("step run status after editing coalesced side comment = %s, want running", got)
			}

			delReq := withURLParam(newRequest(http.MethodDelete, "/api/comments/"+rootB, nil), "commentId", rootB)
			testutil.Call(t, testHandler.DeleteComment, delReq).Want(http.StatusNoContent)

			if got := s.task(t, s.stepID).Status; got != "running" {
				t.Fatalf("step run status after deleting coalesced side comment = %s, want running", got)
			}
		})
	}
}
