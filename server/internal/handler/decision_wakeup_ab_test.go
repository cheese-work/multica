package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/agentsecret"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/datakey"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/featureflag"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func createBoundMemberWakeupForTest(t *testing.T, issueID, agentID, humanID, decisionID, instruction string) string {
	t.Helper()
	req := withURLParam(newRequest(http.MethodPost, "/api/issues/"+issueID+"/wakeups", map[string]any{
		"agent_id":            agentID,
		"kind":                "event",
		"mode":                "once",
		"event_types":         []string{"comment.created"},
		"filter_actor_type":   "member",
		"filter_actor_id":     humanID,
		"decision_request_id": decisionID,
		"instruction":         instruction,
	}), "id", issueID)
	req.Header.Set("X-User-ID", humanID)
	req.Header.Set("X-Actor-Source", "interactive_jwt")
	var created db.IssueWakeup
	testutil.Call(t, testHandler.CreateIssueWakeup, req).Want(http.StatusCreated).JSON(&created)
	wakeupID := uuidToString(created.ID)
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM issue_wakeup WHERE id = $1`, wakeupID) })
	return wakeupID
}

func answerCardHTTPForTest(t *testing.T, decisionID, humanID string, body map[string]any) CommentResponse {
	t.Helper()
	req := withURLParam(newRequest(http.MethodPost, "/api/decision-requests/"+decisionID+"/answer", body), "id", decisionID)
	req.Header.Set("X-User-ID", humanID)
	req.Header.Set("X-Actor-Source", "interactive_jwt")
	var res CommentResponse
	testutil.Call(t, testHandler.AnswerDecisionRequest, req).Want(http.StatusCreated).JSON(&res)
	return res
}

func claimAndStartJoinedForTest(t *testing.T, runtimeID, wantCarrierID string) AgentTaskResponse {
	t.Helper()
	claimReq := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil), "runtimeId", runtimeID)
	claimReq.Header.Set("X-Client-Capabilities", protocol.DaemonCapabilityJoinedWakeupsV1)
	var claimResp struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, claimReq).Want(http.StatusOK).JSON(&claimResp)
	if claimResp.Task == nil || claimResp.Task.ID != wantCarrierID || claimResp.Task.DispatchedAt == nil {
		t.Fatalf("claimed = %+v, want carrier %s with dispatched_at", claimResp.Task, wantCarrierID)
	}
	startReq := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+claimResp.Task.ID+"/start", map[string]any{
		"runtime_id":    runtimeID,
		"dispatched_at": *claimResp.Task.DispatchedAt,
	}), "taskId", claimResp.Task.ID)
	testutil.Call(t, testHandler.StartTask, startReq).Want(http.StatusOK)
	return *claimResp.Task
}

func TestActionDecisionBoundWakeupCapture_CHE11663(t *testing.T) {
	t.Run("single action card answer", func(t *testing.T) {
		resetDecisionLease(t)
		fixture := newActionCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-action-single-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

		const instruction = "Consume action card completion and continue."
		wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), instruction)
		answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})

		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
			t.Fatalf("pre-delivery wakeup receipts = %d, want 0", receipts)
		}

		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)

		var receiptStatus, receiptOutcome string
		dbfx.QueryRow(t, `SELECT r.status, COALESCE(r.outcome, '') FROM decision_wake_receipt r JOIN decision_wake_event e ON e.id = r.event_id WHERE e.request_id = $1`, fixture.decision.ID).Scan(&receiptStatus, &receiptOutcome)
		if receiptStatus != "delivered" || receiptOutcome != "run_enqueued" {
			t.Fatalf("action wake receipt = %s / %s, want delivered / run_enqueued", receiptStatus, receiptOutcome)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("captured issue_wakeup_receipt count = %d, want 1", receipts)
		}

		var carrierID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, fixture.issueID, fixture.agentID).Scan(&carrierID)
		claimed := claimAndStartJoinedForTest(t, runtimeID, carrierID)
		raw, err := json.Marshal(claimed)
		if err != nil {
			t.Fatal(err)
		}
		var task daemon.Task
		if err := json.Unmarshal(raw, &task); err != nil {
			t.Fatal(err)
		}
		if rendered := daemon.BuildPrompt(task, "claude"); !strings.Contains(rendered, instruction) || !strings.Contains(rendered, "[WAKEUP — joined this run]") {
			t.Fatalf("rendered prompt missing joined action instruction:\n%s", rendered)
		}
		runWakeupTick(t)
		var fireCount int32
		var lastTask pgtype.UUID
		dbfx.QueryRow(t, `SELECT fire_count, last_task_id FROM issue_wakeup WHERE id = $1`, wakeupID).Scan(&fireCount, &lastTask)
		if fireCount != 1 || uuidToString(lastTask) != carrierID {
			t.Fatalf("after settlement: fire_count=%d last_task_id=%q, want 1 %s", fireCount, uuidToString(lastTask), carrierID)
		}
	})

	t.Run("action direct reply answer", func(t *testing.T) {
		resetDecisionLease(t)
		fixture := newActionCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-action-reply-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

		wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Handle direct action reply.")
		replyReq := withURLParam(newRequest(http.MethodPost, "/api/issues/"+fixture.issueID+"/comments", map[string]any{
			"content":   "Ran the script directly.",
			"parent_id": uuidToString(fixture.decision.IssueCommentID),
		}), "id", fixture.issueID)
		replyReq.Header.Set("X-User-ID", fixture.humanID)
		replyReq.Header.Set("X-Actor-Source", "interactive_jwt")
		testutil.Call(t, testHandler.CreateComment, replyReq).Want(http.StatusCreated)

		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
			t.Fatalf("pre-delivery reply wakeup receipts = %d, want 0", receipts)
		}

		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)

		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("captured issue_wakeup_receipt count after direct reply = %d, want 1", receipts)
		}
	})

	t.Run("squad two recipients capture once and retract then reanswer sequencing", func(t *testing.T) {
		resetDecisionLease(t)
		fixture := newActionCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-action-squad-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		leader := dbfx.Agent(t, "ab-action-leader", runtimeID)
		squadID := dbfx.Squad(t, "AB Action Squad", leader)
		dbfx.Exec(t, `UPDATE issue SET assignee_type = 'squad', assignee_id = $1 WHERE id = $2`, squadID, fixture.issueID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

		wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Consume squad action answer once.")
		answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})

		leaderReceipt := receiptIDFor(t, fixture.decision.ID, leader)
		dbfx.Exec(t, `UPDATE decision_wake_receipt SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = $1`, leaderReceipt)
		if err := testHandler.deliverDecisionWakeReceipts(context.Background()); err != nil {
			t.Fatal(err)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("after first recipient delivery: wakeup receipts = %d, want 1", receipts)
		}
		dbfx.Exec(t, `UPDATE decision_wake_receipt SET next_attempt_at = clock_timestamp() WHERE id = $1`, leaderReceipt)
		if err := testHandler.deliverDecisionWakeReceipts(context.Background()); err != nil {
			t.Fatal(err)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("after second recipient delivery: wakeup receipts = %d, want 1 (idempotent)", receipts)
		}

		// Retracted event on an undelivered answer produces zero capture on a fresh bound wakeup.
		resetDecisionLease(t)
		fixture2, recordedA := answeredActionFixture(t)
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture2.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture2.taskID, fixture2.chatTaskID)
		finalizeAnswerWake(t, fixture2)
		if err := testHandler.deliverDecisionWakeReceipts(context.Background()); err != nil {
			t.Fatal(err)
		}
		wakeup2 := createBoundMemberWakeupForTest(t, fixture2.issueID, fixture2.agentID, fixture2.humanID, uuidToString(fixture2.decision.ID), "Only live answered event captures.")
		disclaimAnswer(t, fixture2, recordedA.Answer.ID)
		if err := testHandler.deliverDecisionWakeReceipts(context.Background()); err != nil {
			t.Fatal(err)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeup2); receipts != 0 {
			t.Fatalf("retracted event captured %d wakeup receipts, want 0", receipts)
		}
	})

	t.Run("non-answer and hold negatives never capture", func(t *testing.T) {
		for _, tc := range []string{"expired", "withdrawn_human", "superseded", "closed_issue", "intake_held", "held_answer"} {
			t.Run(tc, func(t *testing.T) {
				resetDecisionLease(t)
				fixture := newActionCardFixture(t)
				runtimeID := dbfx.Runtime(t, "ab-neg-"+tc+"-"+uuid.NewString()[:8])
				dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
				dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

				var wakeupID string
				if tc != "closed_issue" {
					wakeupID = createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Negative should not fire")
				}
				switch tc {
				case "expired":
					dbfx.Exec(t, `UPDATE decision_request SET status = 'cancelled', cancel_reason = 'expired', expires_at = clock_timestamp() - interval '1 minute' WHERE id = $1`, fixture.decision.ID)
					cancelComment := dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issueID, "author_type": "agent", "author_id": fixture.agentID, "content": "Expired"})
					reqRow, err := testHandler.Queries.GetDecisionRequest(context.Background(), db.GetDecisionRequestParams{WorkspaceID: fixture.issue.WorkspaceID, ID: fixture.decision.ID})
					if err != nil {
						t.Fatal(err)
					}
					if err := testHandler.recordDecisionWakeEvent(context.Background(), testHandler.Queries, reqRow, "expired", pgtype.UUID{}, parseUUID(cancelComment)); err != nil {
						t.Fatal(err)
					}
				case "withdrawn_human":
					dbfx.Exec(t, `UPDATE decision_request SET status = 'cancelled', cancel_reason = 'agent_withdrawn' WHERE id = $1`, fixture.decision.ID)
					withdrawComment := dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issueID, "author_type": "agent", "author_id": fixture.agentID, "content": "Withdrawn"})
					reqRow, err := testHandler.Queries.GetDecisionRequest(context.Background(), db.GetDecisionRequestParams{WorkspaceID: fixture.issue.WorkspaceID, ID: fixture.decision.ID})
					if err != nil {
						t.Fatal(err)
					}
					if err := testHandler.recordDecisionWakeEvent(context.Background(), testHandler.Queries, reqRow, "withdrawn_human", pgtype.UUID{}, parseUUID(withdrawComment)); err != nil {
						t.Fatal(err)
					}
				case "superseded":
					answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})
					dbfx.Exec(t, `UPDATE decision_wake_event SET superseded_at = clock_timestamp(), superseded_reason = 'answer_disclaimed' WHERE request_id = $1`, fixture.decision.ID)
				case "closed_issue":
					wakeupID = createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Closed should not fire")
					answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})
					dbfx.Exec(t, `UPDATE issue SET status = 'done' WHERE id = $1`, fixture.issueID)
				case "intake_held":
					hold := newHoldFixture(t, nil)
					dbfx.Exec(t, `UPDATE issue SET status = 'backlog', project_id = $1 WHERE id = $2`, hold.projectID, fixture.issueID)
					answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})
				case "held_answer":
					answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})
					dbfx.Exec(t, `UPDATE decision_answer SET wake_at = clock_timestamp() + interval '1 hour' WHERE decision_request_id = $1`, fixture.decision.ID)
				}

				_, runner := newDecisionRunnerFixture(t)
				decisionPass(t, runner)
				if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
					t.Fatalf("%s captured %d wakeup receipts, want 0", tc, receipts)
				}
			})
		}
	})
}

func TestDecisionDeliveryIncompatibleTaskFallback_CHE11663(t *testing.T) {
	attachPRHead := func(t *testing.T, issueID, headSHA string) {
		t.Helper()
		pullID := dbfx.Insert(t, "github_pull_request", testutil.Cols{
			"workspace_id": testWorkspaceID, "installation_id": 1,
			"repo_owner": "test", "repo_name": "decision-b",
			"pr_number": int64(time.Now().UnixNano() % 1000000), "title": "Incompatible task fallback",
			"state": "open", "html_url": "https://example.test/pr/11663",
			"pr_created_at": time.Now(), "pr_updated_at": time.Now(), "head_sha": headSHA,
		})
		dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, issueID, pullID)
	}

	t.Run("normal incompatible tasks fall back to fresh decision enqueue", func(t *testing.T) {
		for _, tc := range []string{
			"running_null_thread_on_pr_issue",
			"running_null_head_on_pr_issue",
			"queued_isolated_wakeup_carrier",
			"running_isolated_wakeup_carrier",
		} {
			t.Run(tc, func(t *testing.T) {
				resetDecisionLease(t)
				fixture := newCardFixture(t)
				runtimeID := dbfx.Runtime(t, "ab-b-norm-"+tc+"-"+uuid.NewString()[:8])
				dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
				dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

				var existingTask string
				switch tc {
				case "running_null_thread_on_pr_issue":
					attachPRHead(t, fixture.issueID, "current-head")
					existingTask = dbfx.Task(t, fixture.agentID, testutil.Cols{
						"issue_id": fixture.issueID, "status": "running", "runtime_id": runtimeID,
						"context": `{"head_sha":"current-head"}`,
					})
				case "running_null_head_on_pr_issue":
					attachPRHead(t, fixture.issueID, "current-head")
					existingTask = dbfx.Task(t, fixture.agentID, testutil.Cols{
						"issue_id": fixture.issueID, "status": "running", "runtime_id": runtimeID,
						"comment_thread_id": fixture.tagID, "trigger_comment_id": fixture.tagID,
					})
				case "queued_isolated_wakeup_carrier":
					wakeupComment := dbfx.Comment(t, fixture.issueID, "wakeup separate thread")
					existingTask = dbfx.Task(t, fixture.agentID, testutil.Cols{
						"issue_id": fixture.issueID, "status": "queued", "runtime_id": runtimeID,
						"trigger_comment_id": wakeupComment, "comment_thread_id": wakeupComment,
						"context": `{"wakeup_id":"` + uuid.NewString() + `"}`,
					})
				case "running_isolated_wakeup_carrier":
					existingTask = dbfx.Task(t, fixture.agentID, testutil.Cols{
						"issue_id": fixture.issueID, "status": "running", "runtime_id": runtimeID,
						"comment_thread_id": fixture.tagID, "trigger_comment_id": fixture.tagID,
						"context": `{"wakeup_id":"` + uuid.NewString() + `"}`,
					})
				}

				wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Consume decision fallback.")
				res := answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "Option B"})

				_, runner := newDecisionRunnerFixture(t)
				decisionPass(t, runner)

				var woken bool
				var outcome string
				dbfx.QueryRow(t, `SELECT woken_at IS NOT NULL, COALESCE(wake_outcome, '') FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID).Scan(&woken, &outcome)
				if !woken || outcome != "run_enqueued" {
					t.Fatalf("%s: woken=%v outcome=%q, want true run_enqueued", tc, woken, outcome)
				}
				if count := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND id <> $3 AND status = 'queued' AND trigger_comment_id = $4`,
					fixture.issueID, fixture.agentID, existingTask, res.ID); count != 1 {
					t.Fatalf("%s: fresh decision task count = %d, want 1", tc, count)
				}
				if intact := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id = $1 AND status IN ('queued', 'running') AND NOT ($2 = ANY(coalesced_comment_ids)) AND trigger_comment_id IS DISTINCT FROM $2::uuid`,
					existingTask, res.ID); intact != 1 {
					t.Fatalf("%s: incompatible existing task %s was mutated or dropped", tc, existingTask)
				}
				if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
					t.Fatalf("%s: captured issue_wakeup_receipt count = %d, want 1", tc, receipts)
				}
			})
		}
	})

	t.Run("action receipt with incompatible running null head falls back to fresh task", func(t *testing.T) {
		resetDecisionLease(t)
		fixture := newActionCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-b-action-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)
		attachPRHead(t, fixture.issueID, "current-head")
		existingTask := dbfx.Task(t, fixture.agentID, testutil.Cols{
			"issue_id": fixture.issueID, "status": "running", "runtime_id": runtimeID,
			"comment_thread_id": fixture.tagID, "trigger_comment_id": fixture.tagID,
		})

		wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Consume action fallback.")
		res := answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})

		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)

		var receiptStatus, receiptOutcome string
		dbfx.QueryRow(t, `SELECT r.status, COALESCE(r.outcome, '') FROM decision_wake_receipt r JOIN decision_wake_event e ON e.id = r.event_id WHERE e.request_id = $1`, fixture.decision.ID).Scan(&receiptStatus, &receiptOutcome)
		if receiptStatus != "delivered" || receiptOutcome != "run_enqueued" {
			t.Fatalf("action receipt = %s / %s, want delivered / run_enqueued", receiptStatus, receiptOutcome)
		}
		if count := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND id <> $3 AND status = 'queued' AND trigger_comment_id = $4`,
			fixture.issueID, fixture.agentID, existingTask, res.ID); count != 1 {
			t.Fatalf("fresh action task count = %d, want 1", count)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("captured issue_wakeup_receipt count = %d, want 1", receipts)
		}
	})

	t.Run("episode with incompatible running null thread falls back to fresh task", func(t *testing.T) {
		runner := newDeliveryRunner(t)
		f := newEpisodeFixture(t, false)
		runtimeID := dbfx.Runtime(t, "ab-b-ep-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, f.agentID)
		f.enter(t)
		attachPRHead(t, f.issueID, "current-head")
		existingTask := dbfx.Task(t, f.agentID, testutil.Cols{
			"issue_id": f.issueID, "status": "running", "runtime_id": runtimeID,
			"context": `{"head_sha":"current-head"}`,
		})

		wakeupID := createBoundMemberWakeupForTest(t, f.issueID, f.agentID, f.humanID, f.requestID, "Consume episode fallback.")
		answerID, _ := f.answerRequest(t, f.requestID, -time.Minute, false)

		decisionPass(t, runner)

		closed := f.closedEpisodes(t)
		if len(closed) != 1 || closed[0].outcome != "run_enqueued" || closed[0].resumeTaskID == existingTask {
			t.Fatalf("closed episodes = %+v (existingTask=%s), want 1 closed with run_enqueued on new task", closed, existingTask)
		}
		if woken, outcome := f.answerState(t, answerID); !woken || outcome != "run_enqueued" {
			t.Fatalf("episode answer woken=%v outcome=%q, want true run_enqueued", woken, outcome)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("episode captured issue_wakeup_receipt count = %d, want 1", receipts)
		}
	})

	t.Run("same-thread dispatched head mismatch rolls back on unique index then succeeds once running", func(t *testing.T) {
		resetDecisionLease(t)
		fixture := newCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-b-dup-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)
		attachPRHead(t, fixture.issueID, "current-head")
		dispatchedTask := dbfx.Task(t, fixture.agentID, testutil.Cols{
			"issue_id": fixture.issueID, "status": "dispatched", "runtime_id": runtimeID,
			"trigger_comment_id": fixture.tagID, "comment_thread_id": fixture.tagID,
			"dispatched_at": time.Now(), "context": `{"head_sha":"other-head"}`,
		})

		wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Retry after dispatched head mismatch clears.")
		answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "Option B"})

		_, runner := newDecisionRunnerFixture(t)
		_, passErr := runner.ProcessPass(context.Background())
		if !errors.Is(passErr, service.ErrDuplicatePendingTask) {
			t.Fatalf("pass 1 error = %v, want service.ErrDuplicatePendingTask", passErr)
		}

		var woken bool
		dbfx.QueryRow(t, `SELECT woken_at IS NOT NULL FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID).Scan(&woken)
		if woken {
			t.Fatal("answer acknowledged while same-thread dispatched head-mismatch task held unique index")
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
			t.Fatalf("rolled-back pass leaked %d wakeup receipts", receipts)
		}

		// Once the dispatched task starts (status='running'), the pending-per-thread unique slot frees up.
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = clock_timestamp() WHERE id = $1`, dispatchedTask)
		decisionPass(t, runner)

		var outcome string
		dbfx.QueryRow(t, `SELECT woken_at IS NOT NULL, COALESCE(wake_outcome, '') FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID).Scan(&woken, &outcome)
		if !woken || outcome != "run_enqueued" {
			t.Fatalf("retry pass after task start: woken=%v outcome=%q, want true run_enqueued", woken, outcome)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("retry pass captured %d wakeup receipts, want 1", receipts)
		}
	})

	t.Run("squad leader conflict refusal stays refused", func(t *testing.T) {
		resetDecisionLease(t)
		fixture := newCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-b-squad-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)
		dbfx.Task(t, fixture.agentID, testutil.Cols{
			"issue_id": fixture.issueID, "status": "running", "runtime_id": runtimeID,
			"is_leader_task": true,
		})
		answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "Option B"})

		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)

		var woken bool
		dbfx.QueryRow(t, `SELECT woken_at IS NOT NULL FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID).Scan(&woken)
		if woken {
			t.Fatal("squad/leader mismatch should remain refused without acknowledgement")
		}
		if count := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued'`, fixture.issueID); count != 0 {
			t.Fatalf("squad conflict refusal enqueued %d tasks, want 0", count)
		}
	})
}

func TestDecisionBoundWakeupUndoGraceAndHold_CHE11663(t *testing.T) {
	t.Run("positive undo grace prevents bound wakeup firing", func(t *testing.T) {
		resetDecisionLease(t)
		setWorkspaceDecisionSettings(t, `{"decision_undo_grace":5}`)
		fixture := newCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-undo-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

		wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Should not fire after undo.")
		result, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option B"})
		if err != nil {
			t.Fatal(err)
		}

		elapse(t, result.Answer.ID, 2)
		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
			t.Fatalf("inside hold wakeup receipts = %d, want 0", receipts)
		}

		undoCall(t, fixture, fixture.humanID).Want(http.StatusOK)
		elapse(t, result.Answer.ID, 8)
		decisionPass(t, runner)
		runWakeupTick(t)

		var fireCount int32
		dbfx.QueryRow(t, `SELECT fire_count FROM issue_wakeup WHERE id = $1`, wakeupID).Scan(&fireCount)
		if fireCount != 0 {
			t.Fatalf("undone wakeup fire_count = %d, want 0", fireCount)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
			t.Fatalf("undone wakeup receipts = %d, want 0", receipts)
		}
	})

	t.Run("no undo fires bound wakeup once after hold expires", func(t *testing.T) {
		resetDecisionLease(t)
		setWorkspaceDecisionSettings(t, `{"decision_undo_grace":5}`)
		fixture := newCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-hold-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

		wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Fire after undo grace.")
		result, err := fixture.answerOnCard(decisionCardAnswerInput{Option: "Option B"})
		if err != nil {
			t.Fatal(err)
		}

		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)
		runWakeupTick(t)
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
			t.Fatalf("during grace wakeup receipts = %d, want 0", receipts)
		}

		elapse(t, result.Answer.ID, 6)
		decisionPass(t, runner)
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 1 {
			t.Fatalf("post-grace wakeup receipts = %d, want 1", receipts)
		}

		var carrierID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, fixture.issueID, fixture.agentID).Scan(&carrierID)
		claimAndStartJoinedForTest(t, runtimeID, carrierID)
		runWakeupTick(t)
		var fireCount int32
		var lastTask pgtype.UUID
		dbfx.QueryRow(t, `SELECT fire_count, last_task_id FROM issue_wakeup WHERE id = $1`, wakeupID).Scan(&fireCount, &lastTask)
		if fireCount != 1 || uuidToString(lastTask) != carrierID {
			t.Fatalf("after grace: fire_count=%d last_task=%s, want 1 %s", fireCount, uuidToString(lastTask), carrierID)
		}
	})
}

func TestBatchChoiceCoveredWakeup_CHE11663(t *testing.T) {
	resetDecisionLease(t)
	fixture := newBatchFixture(t, 2)
	var runtimeID string
	for i, card := range fixture.covered {
		cardRuntime := dbfx.Runtime(t, "ab-batch-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, cardRuntime, card.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, card.taskID, card.chatTaskID)
		if i == 0 {
			runtimeID = cardRuntime
		}
	}
	target := fixture.covered[0]
	wakeupID := createBoundMemberWakeupForTest(t, target.issueID, target.agentID, fixture.batch.humanID, uuidToString(target.decision.ID), "Consume covered batch answer.")

	if _, err := fixture.answerAcknowledged(t, "Option B"); err != nil {
		t.Fatal(err)
	}
	_, runner := newDecisionRunnerFixture(t)
	decisionPass(t, runner)

	var carrierID string
	dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, target.issueID, target.agentID).Scan(&carrierID)
	claimAndStartJoinedForTest(t, runtimeID, carrierID)
	runWakeupTick(t)

	var fireCount int32
	var lastTask pgtype.UUID
	dbfx.QueryRow(t, `SELECT fire_count, last_task_id FROM issue_wakeup WHERE id = $1`, wakeupID).Scan(&fireCount, &lastTask)
	if fireCount != 1 || uuidToString(lastTask) != carrierID {
		t.Fatalf("batch covered wakeup: fire_count=%d last_task=%s, want 1 %s", fireCount, uuidToString(lastTask), carrierID)
	}
}

func TestOldDaemonClaimFallsBackToSeparateWakeupRun_CHE11663(t *testing.T) {
	resetDecisionLease(t)
	fixture := newCardFixture(t)
	runtimeID := dbfx.Runtime(t, "ab-old-daemon-"+uuid.NewString()[:8])
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

	const instruction = "Old daemon separate wakeup run instruction."
	wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), instruction)
	answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "Option B"})

	_, runner := newDecisionRunnerFixture(t)
	decisionPass(t, runner)

	var carrierID string
	dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, fixture.issueID, fixture.agentID).Scan(&carrierID)

	// Claim WITHOUT X-Client-Capabilities: joined-wakeups-v1.
	claimReq := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil), "runtimeId", runtimeID)
	var claimResp struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, claimReq).Want(http.StatusOK).JSON(&claimResp)
	if claimResp.Task == nil || claimResp.Task.ID != carrierID || claimResp.Task.WakeupJoined != "" {
		t.Fatalf("old daemon claim = %+v, want carrier %s without WakeupJoined", claimResp.Task, carrierID)
	}
	startReq := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+carrierID+"/start", map[string]any{
		"runtime_id":    runtimeID,
		"dispatched_at": *claimResp.Task.DispatchedAt,
	}), "taskId", carrierID)
	testutil.Call(t, testHandler.StartTask, startReq).Want(http.StatusOK)

	runWakeupTick(t)
	if runs := wakeupRunsOf(t, wakeupID); runs != 1 {
		t.Fatalf("old daemon separate wakeup runs = %d, want 1", runs)
	}
	var fireCount int32
	var lastTask pgtype.UUID
	dbfx.QueryRow(t, `SELECT fire_count, last_task_id FROM issue_wakeup WHERE id = $1`, wakeupID).Scan(&fireCount, &lastTask)
	if fireCount != 1 || uuidToString(lastTask) == "" || uuidToString(lastTask) == carrierID {
		t.Fatalf("old daemon wakeup settled with fire_count=%d last_task=%s carrier=%s", fireCount, uuidToString(lastTask), carrierID)
	}
}

func TestDistinctRecipientAndOriginator_CHE11663(t *testing.T) {
	t.Run("need_decision owner receives answer while asking agent wakeup does not cross-join", func(t *testing.T) {
		resetDecisionLease(t)
		ensureParkCatalog(t)
		fixture := newCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-distinct-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		ownerAgent := createHandlerTestAgent(t, "Need-decision owner CHE11663", []byte("[]"))
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, ownerAgent)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)
		dbfx.Exec(t, `UPDATE issue SET status = 'need_decision', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, fixture.issueID, ownerAgent)

		ownerWakeup := createBoundMemberWakeupForTest(t, fixture.issueID, ownerAgent, fixture.humanID, uuidToString(fixture.decision.ID), "Owner agent continuation.")
		answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "Option B"})

		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)

		var ownerTaskID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, fixture.issueID, ownerAgent).Scan(&ownerTaskID)
		if ownerTaskID == "" {
			t.Fatal("owner agent did not receive queued decision task")
		}
		if askerTasks := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, fixture.issueID, fixture.agentID); askerTasks != 0 {
			t.Fatalf("asking agent received %d tasks, want 0", askerTasks)
		}
		claimAndStartJoinedForTest(t, runtimeID, ownerTaskID)
		runWakeupTick(t)

		var fireCount int32
		var lastTask pgtype.UUID
		dbfx.QueryRow(t, `SELECT fire_count, last_task_id FROM issue_wakeup WHERE id = $1`, ownerWakeup).Scan(&fireCount, &lastTask)
		if fireCount != 1 || uuidToString(lastTask) != ownerTaskID {
			t.Fatalf("owner wakeup fire_count=%d last_task=%s, want 1 %s", fireCount, uuidToString(lastTask), ownerTaskID)
		}
	})

	t.Run("different wakeup creator does not join another member decision carrier", func(t *testing.T) {
		resetDecisionLease(t)
		fixture := newCardFixture(t)
		runtimeID := dbfx.Runtime(t, "ab-orig-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent SET permission_mode = 'public_to', visibility = 'workspace' WHERE id = $1`, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

		// Unbound comment wakeup created by testUserID; card answered by fixture.humanID.
		otherMemberWakeupReq := withURLParam(newRequest(http.MethodPost, "/api/issues/"+fixture.issueID+"/wakeups", map[string]any{
			"agent_id":    fixture.agentID,
			"kind":        "event",
			"mode":        "once",
			"event_types": []string{"comment.created"},
			"purpose":     "observe",
			"instruction": "Different originator must not swallow.",
		}), "id", fixture.issueID)
		var created db.IssueWakeup
		testutil.Call(t, testHandler.CreateIssueWakeup, otherMemberWakeupReq).Want(http.StatusCreated).JSON(&created)
		wakeupID := uuidToString(created.ID)
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM issue_wakeup WHERE id = $1`, wakeupID) })

		answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "Option B"})
		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)

		var carrierID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, fixture.issueID, fixture.agentID).Scan(&carrierID)
		claimed := claimAndStartJoinedForTest(t, runtimeID, carrierID)
		if strings.Contains(claimed.WakeupJoined, wakeupID) {
			t.Fatalf("different originator wakeup %s incorrectly joined carrier %s", wakeupID, carrierID)
		}
	})
}

func TestNegativeControlsWrongScopeAndAgentComment_CHE11663(t *testing.T) {
	resetDecisionLease(t)
	fixture := newActionCardFixture(t)
	other := newActionCardFixture(t)
	runtimeID := dbfx.Runtime(t, "ab-neg-scope-"+uuid.NewString()[:8])
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id IN ($2, $3)`, runtimeID, fixture.agentID, other.agentID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2, $3, $4)`, fixture.taskID, fixture.chatTaskID, other.taskID, other.chatTaskID)

	wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Exact request only.")

	// 1. Answer to another request on another issue.
	answerCardHTTPForTest(t, uuidToString(other.decision.ID), other.humanID, map[string]any{"option": "done"})
	// 2. Unrelated agent comment on target issue.
	dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issueID, "author_type": "agent", "author_id": fixture.agentID, "content": "Unrelated agent note"})
	// 3. Agent-settled answer row directly inserted for target request.
	agentComment := dbfx.Insert(t, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issueID, "author_type": "agent", "author_id": fixture.agentID, "content": "Agent settled"})
	_ = dbfx.Insert(t, "decision_answer", testutil.Cols{
		"decision_request_id": fixture.decision.ID, "content_snapshot": "Done",
		"effective_at": time.Now().Add(-time.Minute), "wake_at": time.Now().Add(-time.Minute),
		"issue_comment_id": agentComment, "source_comment_id": agentComment, "answer_source": "agent_record",
		"answered_by_task_id": fixture.taskID, "chat_message_ids": "{}",
	})

	_, runner := newDecisionRunnerFixture(t)
	decisionPass(t, runner)
	runWakeupTick(t)

	var fireCount int32
	dbfx.QueryRow(t, `SELECT fire_count FROM issue_wakeup WHERE id = $1`, wakeupID).Scan(&fireCount)
	if fireCount != 0 {
		t.Fatalf("negative controls fired wakeup %d times, want 0", fireCount)
	}
	if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
		t.Fatalf("negative controls captured %d wakeup receipts, want 0", receipts)
	}
}

func TestOverlaySealFailureRollsBackDecisionAndAction_CHE11663(t *testing.T) {
	for _, kind := range []string{"decision", "action"} {
		t.Run(kind, func(t *testing.T) {
			resetDecisionLease(t)
			var fixture askedRecordFixture
			if kind == "action" {
				fixture = newActionCardFixture(t)
			} else {
				fixture = newCardFixture(t)
			}
			runtimeID := dbfx.Runtime(t, "ab-seal-"+kind+"-"+uuid.NewString()[:8])
			dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

			wakeupID := createBoundMemberWakeupForTest(t, fixture.issueID, fixture.agentID, fixture.humanID, uuidToString(fixture.decision.ID), "Must rollback on seal error.")
			if kind == "action" {
				answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "done"})
			} else {
				answerCardHTTPForTest(t, uuidToString(fixture.decision.ID), fixture.humanID, map[string]any{"option": "Option B"})
			}

			h, runner := newDecisionRunnerFixture(t)
			provider := featureflag.NewStaticProvider()
			provider.Set(featureflags.ComposioMCPApps, featureflag.Rule{Default: true})
			h.TaskService.FeatureFlags = featureflag.NewService(provider)
			h.TaskService.Composio = &overlayComposio{overlay: `{"mcpServers":{"composio":{"url":"https://example.test/mcp"}}}`}
			codec := newUnavailableSealCodec(t)
			h.TaskService.AgentSecrets = codec

			_, passErr := runner.ProcessPass(context.Background())
			if passErr == nil || !strings.Contains(passErr.Error(), "seal runtime mcp overlay") {
				if kind == "decision" {
					t.Fatalf("decision pass err = %v, want seal runtime mcp overlay error", passErr)
				}
			}
			if kind == "action" {
				var attempts int32
				var lastErr string
				dbfx.QueryRow(t, `SELECT r.attempt_count, COALESCE(r.last_error, '') FROM decision_wake_receipt r JOIN decision_wake_event e ON e.id = r.event_id WHERE e.request_id = $1`, fixture.decision.ID).Scan(&attempts, &lastErr)
				if attempts != 1 || !strings.Contains(lastErr, "seal runtime mcp overlay") {
					t.Fatalf("action receipt attempts=%d last_error=%q, want 1 seal runtime mcp overlay", attempts, lastErr)
				}
			}

			var woken bool
			dbfx.QueryRow(t, `SELECT woken_at IS NOT NULL FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID).Scan(&woken)
			if woken {
				t.Fatal("overlay seal failure acknowledged answer instead of rolling back")
			}
			if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
				t.Fatalf("overlay seal failure leaked %d wakeup receipts", receipts)
			}
			if tasks := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued'`, fixture.issueID); tasks != 0 {
				t.Fatalf("overlay seal failure left %d queued tasks", tasks)
			}
		})
	}
}

type unavailableKeyStore struct {
	rows []db.ListDataEncryptionKeysRow
}

func (s *unavailableKeyStore) ListDataEncryptionKeys(context.Context) ([]db.ListDataEncryptionKeysRow, error) {
	return s.rows, nil
}

type refusingKMSDecrypter struct{}

func (refusingKMSDecrypter) Decrypt(context.Context, *kms.DecryptInput, ...func(*kms.Options)) (*kms.DecryptOutput, error) {
	return nil, errors.New("AccessDeniedException")
}

func newUnavailableSealCodec(t *testing.T) *agentsecret.Codec {
	t.Helper()
	store := &unavailableKeyStore{}
	codec, err := agentsecret.Load(context.Background(), datakey.Options{
		Getenv: func(k string) string {
			if k == datakey.EnvKMSKeyID {
				return "arn:aws:kms:us-east-1:111122223333:key/test"
			}
			return ""
		},
		Store:  store,
		NewKMS: func(context.Context) (datakey.KMSDecrypter, error) { return refusingKMSDecrypter{}, nil },
	})
	if err != nil {
		t.Fatalf("agentsecret.Load: %v", err)
	}
	store.rows = []db.ListDataEncryptionKeysRow{{ID: 1, WrappedKey: []byte("w")}}
	if err := codec.Reload(context.Background()); err != nil {
		t.Fatalf("codec.Reload: %v", err)
	}
	return codec
}
