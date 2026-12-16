package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func setAgentCommentWakePolicyForTest(t *testing.T, enabled bool) {
	t.Helper()

	var previous []byte
	if err := testPool.QueryRow(context.Background(), `SELECT settings FROM workspace WHERE id=$1`, testWorkspaceID).Scan(&previous); err != nil {
		t.Fatalf("read workspace settings: %v", err)
	}
	t.Cleanup(func() {
		if _, err := testPool.Exec(context.Background(), `UPDATE workspace SET settings=$1 WHERE id=$2`, previous, testWorkspaceID); err != nil {
			t.Errorf("restore workspace settings: %v", err)
		}
	})
	saveWorkspaceSettings(t, testWorkspaceID, map[string]any{agentCommentWakePolicySetting: enabled})
}

func postCommentForTriggerPolicyTest(t *testing.T, issueID, content string) []CommentTriggerOutcome {
	t.Helper()

	req := newRequest(http.MethodPost, "/api/issues/"+issueID+"/comments", map[string]any{"content": content})
	req = withURLParam(req, "id", issueID)
	rec := httptest.NewRecorder()
	testHandler.CreateComment(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateComment: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		TriggerOutcomes []CommentTriggerOutcome `json:"trigger_outcomes"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("decode comment response: %v", err)
	}
	return response.TriggerOutcomes
}

func postAgentCommentForTriggerPolicyTest(t *testing.T, issueID, authorAgentID, taskID, content string) []CommentTriggerOutcome {
	t.Helper()

	req := newRequest(http.MethodPost, "/api/issues/"+issueID+"/comments", map[string]any{"content": content})
	req = withURLParam(req, "id", issueID)
	req.Header.Set("X-Agent-ID", authorAgentID)
	req.Header.Set("X-Task-ID", taskID)
	rec := httptest.NewRecorder()
	testHandler.CreateComment(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateComment: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		TriggerOutcomes []CommentTriggerOutcome `json:"trigger_outcomes"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("decode comment response: %v", err)
	}
	return response.TriggerOutcomes
}

func createAgentCommentTaskForPolicyTest(t *testing.T, agentID, issueID string) string {
	t.Helper()

	taskID := createHandlerTestTaskForAgentOnIssue(t, agentID, issueID)
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET originator_user_id=$1, accountable_user_id=$1 WHERE id=$2`, testUserID, taskID); err != nil {
		t.Fatalf("set comment task originator: %v", err)
	}
	return taskID
}

func TestAgentCommentExplicitAgentMentionTriggersTarget(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	content := "[@Worker](mention://agent/" + fx.OtherID + ") please review"
	triggers, targets := testHandler.computeCommentAgentTriggers(context.Background(), fx.Issue, content, nil, "agent", fx.LeaderID, commentTriggerComputeOptions{})
	if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != fx.OtherID {
		t.Fatalf("explicit agent mention triggers = %+v, want only %s", triggers, fx.OtherID)
	}
	if len(targets) != 1 || targets[0].TargetType != "agent" || targets[0].TargetID != fx.OtherID {
		t.Fatalf("explicit mention outcomes = %+v, want the mentioned agent", targets)
	}
}

func TestAgentCommentWakePolicyCanRestoreLegacyRouting(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, false)

	fx := newSquadCommentTriggerFixture(t)
	triggers, _ := testHandler.computeCommentAgentTriggers(context.Background(), fx.Issue, "worker finished", nil, "agent", fx.OtherID, commentTriggerComputeOptions{})
	if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != fx.LeaderID {
		t.Fatalf("legacy implicit route = %+v, want assigned leader %s", triggers, fx.LeaderID)
	}
}

func TestAgentCommentWakePolicyNullOverrideKeepsStrictRouting(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	var previous []byte
	if err := testPool.QueryRow(context.Background(), `SELECT settings FROM workspace WHERE id=$1`, testWorkspaceID).Scan(&previous); err != nil {
		t.Fatalf("read workspace settings: %v", err)
	}
	t.Cleanup(func() {
		if _, err := testPool.Exec(context.Background(), `UPDATE workspace SET settings=$1 WHERE id=$2`, previous, testWorkspaceID); err != nil {
			t.Errorf("restore workspace settings: %v", err)
		}
	})
	if _, err := testPool.Exec(context.Background(), `UPDATE workspace SET settings=jsonb_set(settings, '{agent_comment_wake_policy_enabled}', 'null'::jsonb, true) WHERE id=$1`, testWorkspaceID); err != nil {
		t.Fatalf("set null comment wake policy: %v", err)
	}

	fx := newSquadCommentTriggerFixture(t)
	triggers, targets := testHandler.computeCommentAgentTriggers(context.Background(), fx.Issue, "worker finished", nil, "agent", fx.OtherID, commentTriggerComputeOptions{})
	if len(triggers) != 0 {
		t.Fatalf("null setting implicit routes = %+v, want none", triggers)
	}
	if len(targets) != 1 || targets[0].ReasonCode != ReasonAgentCommentImplicitRouteSuppressed {
		t.Fatalf("null setting outcomes = %+v, want strict-policy suppression", targets)
	}
}

func TestEditedAgentCommentKeepsAgentRoutingPolicy(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	commentID := dbfx.Comment(t, uuidToString(fx.Issue.ID), "worker finished", testutil.Cols{
		"author_type": "agent",
		"author_id":   fx.OtherID,
	})
	comment, err := testHandler.Queries.GetComment(context.Background(), parseUUID(commentID))
	if err != nil {
		t.Fatalf("load agent comment: %v", err)
	}
	outcomes, _ := testHandler.triggerTasksForComment(context.Background(), fx.Issue, comment, nil, "member", testUserID, testUserID, nil, commentSteerRequest{})
	if len(outcomes) != 1 || outcomes[0].Status != DispatchBlocked || outcomes[0].ReasonCode != ReasonAgentCommentImplicitRouteSuppressed {
		t.Fatalf("edited agent comment outcomes = %+v, want an implicit-route suppression", outcomes)
	}
	var leaderRuns int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, fx.Issue.ID, fx.LeaderID).Scan(&leaderRuns); err != nil {
		t.Fatalf("count assigned leader runs: %v", err)
	}
	if leaderRuns != 0 {
		t.Fatalf("edited agent comment queued %d assigned-leader runs, want none", leaderRuns)
	}
}

func TestEditedAgentCommentPreviewKeepsAgentRoutingPolicy(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	commentID := dbfx.Comment(t, uuidToString(fx.Issue.ID), "worker finished", testutil.Cols{
		"author_type": "agent",
		"author_id":   fx.OtherID,
	})
	preview := previewCommentTriggersForTest(t, uuidToString(fx.Issue.ID), map[string]any{
		"content":            "worker finished with an edit",
		"editing_comment_id": commentID,
	})
	if len(preview.Agents) != 0 {
		t.Fatalf("edited agent comment preview agents = %+v, want no implicit trigger", preview.Agents)
	}
	if len(preview.Blocked) != 1 || preview.Blocked[0].ReasonCode != ReasonAgentCommentImplicitRouteSuppressed {
		t.Fatalf("edited agent comment preview blocked outcomes = %+v, want implicit-route suppression", preview.Blocked)
	}
}

func TestMemberCommentKeepsImplicitSquadRouting(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	triggers, _ := testHandler.computeCommentAgentTriggers(context.Background(), fx.Issue, "please take a look", nil, "member", testUserID, commentTriggerComputeOptions{})
	if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != fx.LeaderID {
		t.Fatalf("member implicit route = %+v, want assigned leader %s", triggers, fx.LeaderID)
	}
}

func TestCommentTriggerRateLimitCoalescesBlocksAndExpires(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)
	authorTaskID := createAgentCommentTaskForPolicyTest(t, fx.LeaderID, issueID)
	content := "[@Worker](mention://agent/" + fx.OtherID + ") please review"

	first := postAgentCommentForTriggerPolicyTest(t, issueID, fx.LeaderID, authorTaskID, content)
	if len(first) != 1 || first[0].Status != DispatchQueued {
		t.Fatalf("first comment outcomes = %+v, want queued", first)
	}
	second := postAgentCommentForTriggerPolicyTest(t, issueID, fx.LeaderID, authorTaskID, content)
	if len(second) != 1 || second[0].Status != DispatchCoalesced {
		t.Fatalf("second comment outcomes = %+v, want coalesced into the pending run", second)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.OtherID); err != nil {
		t.Fatalf("complete first run: %v", err)
	}
	third := postAgentCommentForTriggerPolicyTest(t, issueID, fx.LeaderID, authorTaskID, content)
	if len(third) != 1 || third[0].Status != DispatchBlocked || string(third[0].ReasonCode) != "comment_trigger_rate_limited" {
		t.Fatalf("third comment outcomes = %+v, want blocked with comment_trigger_rate_limited", third)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE comment_trigger_rate_limit SET triggered_at=now()-interval '11 minutes' WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.OtherID); err != nil {
		t.Fatalf("expire comment trigger window: %v", err)
	}
	fourth := postAgentCommentForTriggerPolicyTest(t, issueID, fx.LeaderID, authorTaskID, content)
	if len(fourth) != 1 || fourth[0].Status != DispatchQueued {
		t.Fatalf("fourth comment outcomes = %+v, want queued after expiry", fourth)
	}
	var taskCount int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.OtherID).Scan(&taskCount); err != nil {
		t.Fatalf("count target runs: %v", err)
	}
	if taskCount != 2 {
		t.Fatalf("target run count = %d, want 2 (initial + post-window)", taskCount)
	}
}

func TestMemberCommentTriggersAreNotRateLimited(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)
	if _, err := testPool.Exec(context.Background(), `INSERT INTO comment_trigger_rate_limit (issue_id, agent_id, triggered_at) VALUES ($1, $2, now())`, fx.Issue.ID, fx.LeaderID); err != nil {
		t.Fatalf("seed agent-comment rate limit: %v", err)
	}
	for index := range 2 {
		outcomes := postCommentForTriggerPolicyTest(t, issueID, fmt.Sprintf("member follow-up %d", index))
		for _, outcome := range outcomes {
			if outcome.Status == DispatchBlocked && outcome.ReasonCode == ReasonCommentTriggerRateLimited {
				t.Fatalf("member comment %d outcomes = %+v, want normal member routing despite agent rate-limit state", index+1, outcomes)
			}
		}
	}
	var commentCount, taskCount int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='member'`, fx.Issue.ID).Scan(&commentCount); err != nil {
		t.Fatalf("count member comments: %v", err)
	}
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, fx.Issue.ID, fx.LeaderID).Scan(&taskCount); err != nil {
		t.Fatalf("count member-triggered leader runs: %v", err)
	}
	if commentCount != 2 || taskCount != 1 {
		t.Fatalf("member comments=%d leader runs=%d, want two routed comments covered by one run", commentCount, taskCount)
	}
}

func TestCommentTriggerRateLimitDoesNotApplyToOtherEnqueueSources(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	issueID := createCommentTriggerPreviewIssue(t, "workflow enqueue rate limit bypass", "agent", fx.OtherID)
	content := "[@Worker](mention://agent/" + fx.OtherID + ") please review"
	outcomes := postCommentForTriggerPolicyTest(t, issueID, content)
	if len(outcomes) != 1 || outcomes[0].Status != DispatchQueued {
		t.Fatalf("comment outcomes = %+v, want queued", outcomes)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.OtherID); err != nil {
		t.Fatalf("complete comment-triggered run: %v", err)
	}
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatalf("load issue for non-comment enqueue: %v", err)
	}
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(context.Background(), issue); err != nil {
		t.Fatalf("non-comment issue enqueue was rate-limited: %v", err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.OtherID); err != nil {
		t.Fatalf("complete non-comment issue enqueue: %v", err)
	}
	if _, err := testHandler.TaskService.EnqueueTaskForMention(context.Background(), issue, parseUUID(fx.OtherID), pgtype.UUID{}, service.OriginNamed); err != nil {
		t.Fatalf("non-comment named enqueue was rate-limited: %v", err)
	}
}

func TestConcurrentCommentTriggersStartAtMostOneRun(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)

	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)
	authorTaskID := createAgentCommentTaskForPolicyTest(t, fx.LeaderID, issueID)
	content := "[@Worker](mention://agent/" + fx.OtherID + ") please review"
	type result struct {
		outcomes []CommentTriggerOutcome
		err      error
	}
	results := make(chan result, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			req := newRequest(http.MethodPost, "/api/issues/"+issueID+"/comments", map[string]any{"content": content})
			req = withURLParam(req, "id", issueID)
			req.Header.Set("X-Agent-ID", fx.LeaderID)
			req.Header.Set("X-Task-ID", authorTaskID)
			rec := httptest.NewRecorder()
			testHandler.CreateComment(rec, req)
			if rec.Code != http.StatusCreated {
				results <- result{err: fmt.Errorf("CreateComment: expected 201, got %d: %s", rec.Code, rec.Body.String())}
				return
			}
			var response struct {
				TriggerOutcomes []CommentTriggerOutcome `json:"trigger_outcomes"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
				results <- result{err: err}
				return
			}
			results <- result{outcomes: response.TriggerOutcomes}
		}()
	}
	wait.Wait()
	close(results)
	queued, accounted := 0, 0
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if len(result.outcomes) != 1 {
			t.Fatalf("concurrent trigger outcomes = %+v, want one target outcome", result.outcomes)
		}
		accounted++
		switch result.outcomes[0].Status {
		case DispatchQueued:
			queued++
		case DispatchCoalesced:
		case DispatchBlocked:
			if string(result.outcomes[0].ReasonCode) != "comment_trigger_rate_limited" {
				t.Fatalf("blocked concurrent outcome = %+v, want rate-limited reason", result.outcomes[0])
			}
		default:
			t.Fatalf("concurrent trigger outcome = %+v, want queued/coalesced/limited", result.outcomes[0])
		}
	}
	if queued != 1 || accounted != 2 {
		t.Fatalf("concurrent outcomes = queued %d, accounted %d, want one queued and both accounted", queued, accounted)
	}
	var taskCount int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.OtherID).Scan(&taskCount); err != nil {
		t.Fatalf("count target runs: %v", err)
	}
	if taskCount != 1 {
		t.Fatalf("target run count = %d, want exactly one", taskCount)
	}
}

func TestComputeCommentAgentTriggersMemberAssignedReviewAndNeedDecisionFallback(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setAgentCommentWakePolicyForTest(t, true)
	ctx := context.Background()

	newMemberAssignedIssue := func(t *testing.T, status string) (string, string, string) {
		t.Helper()
		agentA := createHandlerTestAgent(t, "Review Fallback A", nil)
		agentB := createHandlerTestAgent(t, "Review Fallback B", nil)
		issueID := createCommentTriggerPreviewIssue(t, "member-assigned "+status, "member", testUserID)
		dbfx.Exec(t, `UPDATE issue SET status = $2 WHERE id = $1`, issueID, status)
		t.Cleanup(func() {
			testPool.Exec(context.Background(), `DELETE FROM issue_wakeup WHERE issue_id = $1`, issueID)
			testPool.Exec(context.Background(), `DELETE FROM issue_step_assignee WHERE issue_id = $1`, issueID)
			testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)
			testPool.Exec(context.Background(), `DELETE FROM comment WHERE issue_id = $1`, issueID)
		})
		return issueID, agentA, agentB
	}

	loadIssue := func(t *testing.T, issueID string) db.Issue {
		t.Helper()
		issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
		if err != nil {
			t.Fatalf("load issue %s: %v", issueID, err)
		}
		return issue
	}

	for _, status := range []string{"in_review", "need_decision"} {
		t.Run(status+" routes untagged top-level member comment to last non-system agent speaker", func(t *testing.T) {
			issueID, agentA, agentB := newMemberAssignedIssue(t, status)
			dbfx.Comment(t, issueID, "author update", testutil.Cols{"author_type": "agent", "author_id": agentA})
			dbfx.Comment(t, issueID, "review PASS and next action", testutil.Cols{"author_type": "agent", "author_id": agentB})
			dbfx.Comment(t, issueID, "status moved", testutil.Cols{"author_type": "system", "author_id": testUserID, "type": "status_change"})

			issue := loadIssue(t, issueID)
			triggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "rollout done, exit 0", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
			if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentB {
				t.Fatalf("status=%s triggers = %+v, want only last non-system speaker %s", status, triggers, agentB)
			}

			postCommentForTriggerPolicyTest(t, issueID, "rollout done, exit 0")
			var taskCount int
			if err := testPool.QueryRow(ctx, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, issueID, agentB).Scan(&taskCount); err != nil {
				t.Fatalf("count queued tasks: %v", err)
			}
			if taskCount != 1 {
				t.Fatalf("status=%s queued runs for last speaker %s = %d, want 1", status, agentB, taskCount)
			}
		})
	}

	t.Run("skips archived or deleted agent speaker and recompute ignores later speakers", func(t *testing.T) {
		issueID, agentA, agentB := newMemberAssignedIssue(t, "in_review")
		dbfx.Comment(t, issueID, "earlier live speaker", testutil.Cols{"author_type": "agent", "author_id": agentA})
		memberCommentID := dbfx.Comment(t, issueID, "member reply", testutil.Cols{"author_type": "member", "author_id": testUserID})
		laterCommentID := dbfx.Comment(t, issueID, "later speaker", testutil.Cols{"author_type": "agent", "author_id": agentB})

		issue := loadIssue(t, issueID)
		recomputed, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "member reply", nil, "member", testUserID, commentTriggerComputeOptions{
			ExcludeTriggerCommentID: parseUUID(memberCommentID),
			OriginatorUserID:        testUserID,
		})
		if len(recomputed) != 1 || uuidToString(recomputed[0].Agent.ID) != agentA {
			t.Fatalf("recomputed triggers = %+v, want earlier speaker %s", recomputed, agentA)
		}

		dbfx.Exec(t, `UPDATE comment SET deleted_at = now() WHERE id = $1`, laterCommentID)
		dbfx.Comment(t, issueID, "archived speaker", testutil.Cols{"author_type": "agent", "author_id": agentB})
		dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, agentB)

		triggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "output pasted", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentA {
			t.Fatalf("triggers after delete/archive = %+v, want live speaker %s", triggers, agentA)
		}
	})

	t.Run("falls back to outgoing author then recent non-system task when no prior agent comment exists", func(t *testing.T) {
		issueID, agentA, agentB := newMemberAssignedIssue(t, "in_review")
		dbfx.Exec(t, `
			INSERT INTO issue_step_assignee (issue_id, status_key, workspace_id, assignee_type, assignee_id, set_by_type)
			VALUES ($1, $2, $3, 'agent', $4, 'system')
		`, issueID, issueworkflow.AuthorStepKey, testWorkspaceID, agentA)

		issue := loadIssue(t, issueID)
		triggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "host command finished", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentA {
			t.Fatalf("sticky author fallback triggers = %+v, want %s", triggers, agentA)
		}

		// Without sticky author, fall back to the newest non-system task actor (skipping budget_recovery).
		dbfx.Exec(t, `DELETE FROM issue_step_assignee WHERE issue_id = $1`, issueID)
		createHandlerTestTaskForAgentOnIssue(t, agentA, issueID)
		recoveryTaskID := createHandlerTestTaskForAgentOnIssue(t, agentB, issueID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET task_kind = 'budget_recovery' WHERE id = $1`, recoveryTaskID)

		triggers, _ = testHandler.computeCommentAgentTriggers(ctx, issue, "host command finished", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentA {
			t.Fatalf("recent task actor fallback triggers = %+v, want %s", triggers, agentA)
		}
	})

	t.Run("falls back to workflow approved or need_decision handler when no prior agent activity exists", func(t *testing.T) {
		issueID, agentA, agentB := newMemberAssignedIssue(t, "in_review")
		stepsJSON, err := json.Marshal([]map[string]any{
			{"status_key": "todo", "handler": map[string]any{"type": "none"}},
			{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}},
			{"status_key": "approved", "handler": map[string]any{"type": "agent", "id": agentA}},
			{"status_key": "need_decision", "handler": map[string]any{"type": "agent", "id": agentB}},
			{"status_key": "done", "handler": map[string]any{"type": "none"}},
			{"status_key": "cancelled", "handler": map[string]any{"type": "none"}},
		})
		if err != nil {
			t.Fatalf("marshal steps: %v", err)
		}
		workflowID := dbfx.Insert(t, "issue_workflow", testutil.Cols{
			"workspace_id":       testWorkspaceID,
			"name":               "Review Fallback " + workflowTestSuffix(),
			"description":        "",
			"initial_status_key": "todo",
			"steps":              string(stepsJSON),
			"owner_id":           testUserID,
		})
		dbfx.Exec(t, `UPDATE issue SET workflow_id = $2 WHERE id = $1`, issueID, workflowID)

		issue := loadIssue(t, issueID)
		triggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "please continue", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentA {
			t.Fatalf("in_review workflow approved handler triggers = %+v, want %s", triggers, agentA)
		}

		dbfx.Exec(t, `UPDATE issue SET status = 'need_decision' WHERE id = $1`, issueID)
		issue = loadIssue(t, issueID)
		triggers, _ = testHandler.computeCommentAgentTriggers(ctx, issue, "answer here", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentB {
			t.Fatalf("need_decision workflow handler triggers = %+v, want %s", triggers, agentB)
		}
	})

	t.Run("suppressed when an enabled unbound member comment.created wakeup matches", func(t *testing.T) {
		issueID, _, agentB := newMemberAssignedIssue(t, "in_review")
		dbfx.Comment(t, issueID, "review PASS", testutil.Cols{"author_type": "agent", "author_id": agentB})
		issue := loadIssue(t, issueID)

		// Matching enabled unbound member comment.created wakeup suppresses fallback.
		wakeupID := dbfx.Insert(t, "issue_wakeup", testutil.Cols{
			"id":                testutil.Raw("gen_random_uuid()"),
			"workspace_id":      testWorkspaceID,
			"issue_id":          issueID,
			"agent_id":          agentB,
			"created_by":        testUserID,
			"instruction":       "watch human reply",
			"kind":              "event",
			"mode":              "continuous",
			"event_types":       testutil.Raw(`ARRAY['comment.created']`),
			"filter_actor_type": "member",
			"filter_actor_id":   testUserID,
			"enabled":           true,
		})
		triggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "output pasted", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 0 {
			t.Fatalf("matching member wakeup triggers = %+v, want none", triggers)
		}

		// Decision-bound wakeups only fire on decision answers (migration 99975),
		// so they do not match plain untagged top-level member comments.
		dbfx.Exec(t, `UPDATE issue_wakeup SET decision_request_id = gen_random_uuid() WHERE id = $1`, wakeupID)
		triggers, _ = testHandler.computeCommentAgentTriggers(ctx, issue, "output pasted", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentB {
			t.Fatalf("decision-bound wakeup triggers = %+v, want fallback to %s", triggers, agentB)
		}

		// Disabled or expired unbound wakeups also do not suppress fallback.
		dbfx.Exec(t, `UPDATE issue_wakeup SET decision_request_id = NULL, enabled = false WHERE id = $1`, wakeupID)
		triggers, _ = testHandler.computeCommentAgentTriggers(ctx, issue, "output pasted", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentB {
			t.Fatalf("disabled wakeup triggers = %+v, want fallback to %s", triggers, agentB)
		}

		dbfx.Exec(t, `UPDATE issue_wakeup SET enabled = true, expires_at = now() - interval '1 minute' WHERE id = $1`, wakeupID)
		triggers, _ = testHandler.computeCommentAgentTriggers(ctx, issue, "output pasted", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(triggers) != 1 || uuidToString(triggers[0].Agent.ID) != agentB {
			t.Fatalf("expired wakeup triggers = %+v, want fallback to %s", triggers, agentB)
		}
	})

	t.Run("negative controls stay silent", func(t *testing.T) {
		issueID, _, agentB := newMemberAssignedIssue(t, "in_review")
		dbfx.Comment(t, issueID, "review PASS", testutil.Cols{"author_type": "agent", "author_id": agentB})
		memberRootID := dbfx.Comment(t, issueID, "member note", testutil.Cols{"author_type": "member", "author_id": testUserID})
		memberRoot, err := testHandler.Queries.GetComment(ctx, parseUUID(memberRootID))
		if err != nil {
			t.Fatalf("load member root comment: %v", err)
		}
		issue := loadIssue(t, issueID)

		for _, content := range []string{
			"/note keeping this private",
			"[@Human](mention://member/" + testUserID + ") FYI",
			"[@all](mention://all/all) FYI",
		} {
			triggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, content, nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
			if len(triggers) != 0 {
				t.Fatalf("content=%q triggers = %+v, want none", content, triggers)
			}
		}

		// Plain reply under a member-authored root must remain silent.
		replyTriggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "member reply", &memberRoot, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
		if len(replyTriggers) != 0 {
			t.Fatalf("member-to-member reply triggers = %+v, want none", replyTriggers)
		}

		for _, status := range []string{"done", "cancelled", "backlog", "todo", "in_progress", "blocked"} {
			dbfx.Exec(t, `UPDATE issue SET status = $2 WHERE id = $1`, issueID, status)
			issue = loadIssue(t, issueID)
			triggers, _ := testHandler.computeCommentAgentTriggers(ctx, issue, "plain comment", nil, "member", testUserID, commentTriggerComputeOptions{OriginatorUserID: testUserID})
			if len(triggers) != 0 {
				t.Fatalf("status=%s triggers = %+v, want none", status, triggers)
			}
		}
	})
}
