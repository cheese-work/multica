package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/commentguard"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestUnpromptedDecisionRecordRollback(test *testing.T) {
	for _, query := range []string{"CreateDecisionRequest", "CreateDecisionAnswer", "CreateComment", "CreateChatMessage", "MarkDecisionRequestAnswered"} {
		test.Run(query, func(test *testing.T) {
			fixture := newAskedRecordFixture(test)
			input := fixture.recordInput()
			input.ParentID, input.EscalationClass = pgtype.UUID{}, "reversible"
			failure := errors.New("injected rollback")
			useRequestCoreStarter(test, &requestCoreStarter{base: testHandler.TxStarter, query: "-- name: " + query, fail: failure})
			result, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, input)
			if !errors.Is(err, failure) || result.Answer.ID.Valid || dbfx.Count(test, `SELECT count(*) FROM decision_request WHERE issue_id = $1 AND origin = 'unprompted'`, fixture.issueID) != 0 {
				test.Fatalf("partial unprompted commit: %+v %v", result, err)
			}
			fixture.assertRecordCounts(test, 0)
		})
	}
}

func TestDecisionWithdrawalRollback(test *testing.T) {
	for _, query := range []string{"CreateComment", "WithdrawDecisionAnswer", "ReopenDecisionRequest", "CancelWithdrawnDecisionRequest"} {
		test.Run(query, func(test *testing.T) {
			fixture := newAskedRecordFixture(test)
			record, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
			if err != nil {
				test.Fatal(err)
			}
			if query == "CancelWithdrawnDecisionRequest" {
				dbfx.Exec(test, `UPDATE chat_session SET status = 'archived' WHERE id = $1`, fixture.sessionID)
			}
			failure := errors.New("withdrawal rollback")
			useRequestCoreStarter(test, &requestCoreStarter{base: testHandler.TxStarter, query: "-- name: " + query, fail: failure})
			result, err := testHandler.disclaimDecisionAnswerTx(fixture.recordRequest(), fixture.issue.WorkspaceID, record.Answer.ID, parseUUID(fixture.humanID))
			if !errors.Is(err, failure) || result.Answer.ID.Valid {
				test.Fatalf("unexpected rollback result: %+v %v", result, err)
			}
			if dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE id = $1 AND disclaimed_at IS NULL AND withdrawal_comment_id IS NULL AND disclaim_comment_posted_at IS NULL`, record.Answer.ID) != 1 || dbfx.Count(test, `SELECT count(*) FROM comment WHERE issue_id = $1 AND decision_comment_kind IN ('disclaim','cancel')`, fixture.issueID) != 0 || dbfx.Count(test, `SELECT count(*) FROM decision_request WHERE id = $1 AND status = 'answered'`, record.Request.ID) != 1 {
				test.Fatal("withdrawal leaked comments, receipts or state")
			}
		})
	}
}

func TestDecisionWithdrawalArchiveOrders(test *testing.T) {
	for _, first := range []string{"archive", "withdraw"} {
		test.Run(first, func(test *testing.T) {
			fixture := newAskedRecordFixture(test)
			record, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
			if err != nil {
				test.Fatal(err)
			}
			original := *testHandler
			query := "-- name: WithdrawDecisionAnswer"
			if first == "archive" {
				query = "-- name: DecisionOpenLaneExists"
			}
			paused, unblock := pauseDecisionTransaction(test, query)
			withdraw := func(handler *Handler) <-chan error {
				finished := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					_, err := handler.disclaimDecisionAnswerTx(fixture.recordRequest().WithContext(ctx), fixture.issue.WorkspaceID, record.Answer.ID, parseUUID(fixture.humanID))
					finished <- err
				}()
				return finished
			}
			var archived <-chan int
			var withdrawn <-chan error
			request := decisionSessionRequestForHuman(test, fixture.requestCoreFixture, "archive")
			if first == "archive" {
				archived = startDecisionSessionAction(test, testHandler, request, "archive")
			} else {
				withdrawn = withdraw(testHandler)
			}
			holderPID := awaitDecisionPause(test, paused)
			if first == "archive" {
				withdrawn = withdraw(&original)
			} else {
				archived = startDecisionSessionAction(test, &original, request, "archive")
			}
			if !waitForWaiterBlockedBy(test, holderPID, 3*time.Second) {
				test.Fatal("archive/withdraw did not contend on the session fence")
			}
			unblock()
			if err := <-withdrawn; err != nil {
				test.Fatal(err)
			}
			wantedArchive, wantedRequest := http.StatusOK, "cancelled"
			if first == "withdraw" {
				wantedArchive, wantedRequest = http.StatusConflict, "open"
			}
			if status := awaitDecisionSessionAction(test, archived); status != wantedArchive {
				test.Fatalf("archive status=%d want=%d", status, wantedArchive)
			}
			if dbfx.Count(test, `SELECT count(*) FROM decision_request WHERE id = $1 AND status = $2`, record.Request.ID, wantedRequest) != 1 {
				test.Fatal("archive/withdraw ordering changed request outcome")
			}
		})
	}
}

func TestDecisionWithdrawalRaiseOrders(test *testing.T) {
	for _, first := range []string{"raise", "withdraw"} {
		test.Run(first, func(test *testing.T) {
			fixture := newAskedRecordFixture(test)
			record, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
			if err != nil {
				test.Fatal(err)
			}
			original := *testHandler
			query := "-- name: WithdrawDecisionAnswer"
			if first == "raise" {
				query = "-- name: LockDecisionAnswer"
			}
			paused, unblock := pauseDecisionTransaction(test, query)
			start := func(handler *Handler, operation string) <-chan error {
				finished := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					if operation == "withdraw" {
						_, err := handler.disclaimDecisionAnswerTx(fixture.recordRequest().WithContext(ctx), fixture.issue.WorkspaceID, record.Answer.ID, parseUUID(fixture.humanID))
						finished <- err
						return
					}
					transaction, err := handler.TxStarter.Begin(ctx)
					if err != nil {
						finished <- err
						return
					}
					defer transaction.Rollback(ctx)
					queries := handler.Queries.WithTx(transaction)
					if _, err = queries.LockWorkspaceForChatSessionCreate(ctx, fixture.issue.WorkspaceID); err == nil {
						_, err = queries.LockDecisionRequest(ctx, db.LockDecisionRequestParams{WorkspaceID: fixture.issue.WorkspaceID, ID: record.Request.ID})
					}
					if err == nil {
						_, err = queries.LockDecisionAnswer(ctx, db.LockDecisionAnswerParams{WorkspaceID: fixture.issue.WorkspaceID, ID: record.Answer.ID})
					}
					if err == nil {
						_, err = transaction.Exec(ctx, `UPDATE decision_request SET escalation_class = 'spend' WHERE id = $1 AND status <> 'cancelled'`, record.Request.ID)
					}
					if err == nil {
						_, err = transaction.Exec(ctx, `UPDATE decision_answer SET effective_at = clock_timestamp() + interval '10 minutes' WHERE id = $1 AND disclaimed_at IS NULL`, record.Answer.ID)
					}
					if err == nil {
						err = transaction.Commit(ctx)
					}
					finished <- err
				}()
				return finished
			}
			firstDone := start(testHandler, first)
			holderPID := awaitDecisionPause(test, paused)
			second := "raise"
			if first == "raise" {
				second = "withdraw"
			}
			secondDone := start(&original, second)
			if !waitForWaiterBlockedBy(test, holderPID, 3*time.Second) {
				test.Fatal("raise/withdraw did not contend on the request fence")
			}
			unblock()
			if err := <-firstDone; err != nil {
				test.Fatal(err)
			}
			if err := <-secondDone; err != nil {
				test.Fatal(err)
			}
			if dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE id = $1 AND disclaimed_at IS NOT NULL AND wake_at IS NULL`, record.Answer.ID) != 1 {
				test.Fatal("raise resurrected a withdrawn answer or made it effective")
			}
		})
	}
}

func TestDecisionWithdrawalReusableForWorker(test *testing.T) {
	fixture := newAskedRecordFixture(test)
	record, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
	if err != nil {
		test.Fatal(err)
	}
	transaction, err := testPool.Begin(context.Background())
	if err != nil {
		test.Fatal(err)
	}
	defer transaction.Rollback(context.Background())
	queries := testHandler.Queries.WithTx(transaction)
	ctx := context.Background()
	if _, err := queries.LockWorkspaceForChatSessionCreate(ctx, fixture.issue.WorkspaceID); err != nil {
		test.Fatal(err)
	}
	if _, err := queries.LockDecisionSession(ctx, db.LockDecisionSessionParams{WorkspaceID: fixture.issue.WorkspaceID, ID: record.Request.ChatSessionID}); err != nil {
		test.Fatal(err)
	}
	if _, err := commentguard.LockThreadForReplyAndLoadRoot(ctx, queries, fixture.issue.WorkspaceID, record.Request.IssueCommentID); err != nil {
		test.Fatal(err)
	}
	if _, err := queries.LockDecisionIssue(ctx, db.LockDecisionIssueParams{WorkspaceID: fixture.issue.WorkspaceID, ID: fixture.issue.ID}); err != nil {
		test.Fatal(err)
	}
	if _, err := queries.LockDecisionRequest(ctx, db.LockDecisionRequestParams{WorkspaceID: fixture.issue.WorkspaceID, ID: record.Request.ID}); err != nil {
		test.Fatal(err)
	}
	if _, err := queries.LockDecisionAnswer(ctx, db.LockDecisionAnswerParams{WorkspaceID: fixture.issue.WorkspaceID, ID: record.Answer.ID}); err != nil {
		test.Fatal(err)
	}
	result, err := decisiontx.Withdraw(ctx, queries, record.Request, record.Answer, "active", "source_removed", pgtype.UUID{})
	if err != nil || result.Answer.DisclaimReason.String != "source_removed" || result.Request.Status != "open" || result.Answer.ContentSnapshot != record.Answer.ContentSnapshot || result.Answer.SourceChatSessionID != record.Answer.SourceChatSessionID || len(result.Comments) != 1 {
		test.Fatalf("worker withdrawal contract: %+v %v", result, err)
	}
	repeated, err := decisiontx.Withdraw(ctx, queries, result.Request, result.Answer, "active", "source_removed", pgtype.UUID{})
	if err != nil || len(repeated.Comments) != 0 || repeated.Answer.WithdrawalCommentID != result.Answer.WithdrawalCommentID {
		test.Fatalf("worker retry is not idempotent: %+v %v", repeated, err)
	}
	if err := transaction.Commit(context.Background()); err != nil {
		test.Fatal(err)
	}
}

func TestDecisionWithdrawalCancelledReasonsAndWakeHistory(test *testing.T) {
	for _, reason := range []string{"issue_closed", "human_removed", "agent_archived", "lane_archived"} {
		for _, wake := range []string{"pending", "delivered", "skipped"} {
			test.Run(reason+"/"+wake, func(test *testing.T) {
				fixture := newAskedRecordFixture(test)
				record, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
				if err != nil {
					test.Fatal(err)
				}
				dbfx.Exec(test, `UPDATE decision_request SET status = 'cancelled', cancel_reason = $1, cancel_notice_posted_at = clock_timestamp() WHERE id = $2`, reason, record.Request.ID)
				dbfx.Exec(test, `UPDATE chat_session SET status = 'archived' WHERE id = $1`, fixture.sessionID)
				if wake != "pending" {
					outcome := "run_enqueued"
					if wake == "skipped" {
						outcome = "skipped_ineligible"
					}
					dbfx.Exec(test, `UPDATE decision_answer SET wake_at = clock_timestamp(), woken_at = clock_timestamp(), wake_outcome = $1 WHERE id = $2`, outcome, record.Answer.ID)
				}
				result, err := testHandler.disclaimDecisionAnswerTx(fixture.recordRequest(), fixture.issue.WorkspaceID, record.Answer.ID, parseUUID(fixture.humanID))
				if err != nil {
					test.Fatal(err)
				}
				if result.Request.Status != "cancelled" || result.Request.CancelReason.String != reason || result.Request.ChatSessionID != record.Request.ChatSessionID || !result.Answer.DisclaimedAt.Valid || result.Answer.ContentSnapshot != record.Answer.ContentSnapshot || result.Answer.SourceChatSessionID != record.Answer.SourceChatSessionID || result.Answer.ChatMessageIds[0] != record.Answer.ChatMessageIds[0] || result.Answer.WokenAt.Valid != (wake != "pending") || result.Answer.WakeAt.Valid != (wake != "pending") || result.Answer.RetractionDeliveredAt.Valid || len(result.Comments) != 1 {
					test.Fatalf("cancel/wake history changed: %+v", result)
				}
			})
		}
	}
}

func TestDecisionWithdrawMergedCloseoutAssigneeCanWithdrawPreMergeCard(test *testing.T) {
	f := newPreMergeDeadlockFixture(test, 91126450)
	firePRWebhook(test, f.secret, f.installationID, 51, f.identifier+": fix stall", "Closes "+f.identifier, "feat/fix-stall", "opened")
	cardID := f.openCard(test, "product_direction", "Do you accept PR #51 for merge into main?")

	// Simulate an issue that already transitioned to merged before auto-withdraw existed,
	// leaving Reviewer Agent A's pre-merge card open while Closeout Agent B owns merged.
	dbfx.Exec(test, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, f.taskID)
	dbfx.Exec(test, `UPDATE github_pull_request SET state = 'merged', merged_at = clock_timestamp(), base_ref = 'main', default_branch = 'main' WHERE installation_id = $1 AND pr_number = 51`, f.installationID)
	dbfx.Exec(test, `UPDATE issue SET status = 'merged', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, f.issueID, f.closeoutAgent)
	dbfx.Exec(test, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'status_changed', '{"from":"in_review","to":"merged"}'::jsonb)`, testWorkspaceID, f.issueID)

	closeoutTask := dbfx.Task(test, f.closeoutAgent, testutil.Cols{
		"issue_id": f.issueID, "status": "running", "runtime_id": handlerTestRuntimeID(test), "workflow_step": "merged",
	})
	closeoutHeaders := map[string]string{
		"X-Actor-Source": "task_token", "X-Agent-ID": f.closeoutAgent, "X-Task-ID": closeoutTask,
	}

	// Closing before withdrawing is still guarded.
	issueWriters[0].write(test, f.issueID, map[string]any{"status": "done", "suppress_run": true}, closeoutHeaders).Want(http.StatusConflict)

	callWithdraw := func(reason string) db.DecisionRequest {
		req := withURLParam(newRequest(http.MethodPost, "/api/decisions/"+cardID+"/withdraw", map[string]any{"reason": reason}), "id", cardID)
		for k, v := range closeoutHeaders {
			req.Header.Set(k, v)
		}
		var out db.DecisionRequest
		resp := testutil.Call(test, testHandler.WithdrawDecision, req).Want(http.StatusOK)
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			test.Fatal(err)
		}
		return out
	}

	first := callWithdraw("PR #51 has merged into main, so the pre-merge review ask is moot.")
	replay := callWithdraw("PR #51 has merged into main, so the pre-merge review ask is moot.")
	if first.Status != "cancelled" || first.CancelReason.String != "agent_withdrawn" || !strings.HasPrefix(first.WithdrawReason, "superseded_by_pr_merge") || first.WithdrawnByTaskID != parseUUID(closeoutTask) {
		test.Fatalf("unexpected withdrawn card: %+v", first)
	}
	if replay.ID != first.ID || replay.WithdrawReason != first.WithdrawReason {
		test.Fatalf("replay mismatch: first=%+v replay=%+v", first, replay)
	}
	if cancelComments := dbfx.Count(test, `SELECT count(*) FROM comment WHERE decision_request_id = $1 AND decision_comment_kind = 'cancel'`, cardID); cancelComments != 1 {
		test.Fatalf("cancel comments = %d, want 1", cancelComments)
	}

	// Now Closeout Agent B closes the issue to done cleanly with zero zombie cards.
	issueWriters[0].write(test, f.issueID, map[string]any{"status": "done", "suppress_run": true}, closeoutHeaders).Want(http.StatusOK)
	wantIssueStatus(test, f.issueID, "done")
}

func TestDecisionWithdrawMergedCloseoutAssigneeRefusesNonPreMergeOrUnauthorizedCards(test *testing.T) {
	cases := []struct {
		name     string
		class    string
		decision string
		mutate   func(t *testing.T, f preMergeDeadlockFixture, cardID string, callerAgent, callerTask *string)
	}{
		{
			name: "non-assignee third agent", class: "product_direction", decision: "Do you accept PR #61 for merge into main?",
			mutate: func(t *testing.T, f preMergeDeadlockFixture, _ string, callerAgent, callerTask *string) {
				other := createHandlerTestAgent(t, "Unassigned third agent", []byte("[]"))
				*callerAgent = other
				*callerTask = dbfx.Task(t, other, testutil.Cols{"issue_id": f.issueID, "status": "running", "runtime_id": handlerTestRuntimeID(t), "workflow_step": "merged"})
			},
		},
		{
			name: "issue not in merged status", class: "product_direction", decision: "Do you accept PR #61 for merge into main?",
			mutate: func(t *testing.T, f preMergeDeadlockFixture, _ string, _, _ *string) {
				dbfx.Exec(t, `UPDATE issue SET status = 'in_review' WHERE id = $1`, f.issueID)
			},
		},
		{
			name: "linked PR still open", class: "product_direction", decision: "Do you accept PR #61 for merge into main?",
			mutate: func(t *testing.T, f preMergeDeadlockFixture, _ string, _, _ *string) {
				dbfx.Exec(t, `UPDATE github_pull_request SET state = 'open', merged_at = NULL WHERE installation_id = $1 AND pr_number = 61`, f.installationID)
			},
		},
		{
			name: "linked PR merged into non-default branch", class: "product_direction", decision: "Do you accept PR #61 for merge into main?",
			mutate: func(t *testing.T, f preMergeDeadlockFixture, _ string, _, _ *string) {
				dbfx.Exec(t, `UPDATE github_pull_request SET base_ref = 'feat/stack-parent', default_branch = 'main' WHERE installation_id = $1 AND pr_number = 61`, f.installationID)
			},
		},
		{name: "deploy card", class: "deploy", decision: "Approve production deploy for PR #61?"},
		{name: "irreversible card", class: "irreversible", decision: "Approve irreversible migration in PR #61?"},
		{name: "spend card", class: "spend", decision: "Approve spend increase for PR #61?"},
		{name: "publish card", class: "publish", decision: "Approve public release notes for PR #61?"},
		{name: "unrelated product_direction card", class: "product_direction", decision: "Should archived projects return 404 or 403?"},
		{
			name: "post-merge card opened after entering merged", class: "product_direction", decision: "PR #61 merged; should we accept follow-up merge option A or B?",
			mutate: func(t *testing.T, f preMergeDeadlockFixture, cardID string, _, _ *string) {
				dbfx.Exec(t, `UPDATE decision_request SET created_at = clock_timestamp() + interval '5 minutes' WHERE id = $1`, cardID)
			},
		},
	}
	for index, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			f := newPreMergeDeadlockFixture(test, int64(91126460+index))
			firePRWebhook(test, f.secret, f.installationID, 61, f.identifier+": fix", "Closes "+f.identifier, "feat/fix", "opened")
			cardID := f.openCard(test, tc.class, tc.decision)

			dbfx.Exec(test, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, f.taskID)
			dbfx.Exec(test, `UPDATE github_pull_request SET state = 'merged', merged_at = clock_timestamp(), base_ref = 'main', default_branch = 'main' WHERE installation_id = $1 AND pr_number = 61`, f.installationID)
			dbfx.Exec(test, `UPDATE issue SET status = 'merged', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, f.issueID, f.closeoutAgent)
			dbfx.Exec(test, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'status_changed', '{"from":"in_review","to":"merged"}'::jsonb)`, testWorkspaceID, f.issueID)

			callerAgent := f.closeoutAgent
			callerTask := dbfx.Task(test, f.closeoutAgent, testutil.Cols{
				"issue_id": f.issueID, "status": "running", "runtime_id": handlerTestRuntimeID(test), "workflow_step": "merged",
			})
			if tc.mutate != nil {
				tc.mutate(test, f, cardID, &callerAgent, &callerTask)
			}

			req := withURLParam(newRequest(http.MethodPost, "/api/decisions/"+cardID+"/withdraw", map[string]any{"reason": "Attempt cross-agent withdraw."}), "id", cardID)
			req.Header.Set("X-Actor-Source", "task_token")
			req.Header.Set("X-Agent-ID", callerAgent)
			req.Header.Set("X-Task-ID", callerTask)
			testutil.Call(test, testHandler.WithdrawDecision, req).Want(http.StatusForbidden)

			stored, err := testHandler.Queries.GetDecisionRequest(context.Background(), db.GetDecisionRequestParams{
				WorkspaceID: parseUUID(testWorkspaceID), ID: parseUUID(cardID),
			})
			if err != nil {
				test.Fatal(err)
			}
			if stored.Status != "open" || stored.CancelReason.Valid {
				test.Fatalf("refused withdraw altered card: status=%s cancel_reason=%q", stored.Status, stored.CancelReason.String)
			}
		})
	}
}
