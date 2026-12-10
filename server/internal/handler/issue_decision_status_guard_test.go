package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestAgentCannotCloseIssueWithOpenDecision(t *testing.T) {
	createTestCustomStatus(t, "agent_accepted", "done")
	for _, writer := range issueWriters {
		for _, withDescription := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/description=%t", writer.name, withDescription), func(t *testing.T) {
				fixture := newAskedRecordFixture(t)
				dbfx.Exec(t, `UPDATE issue SET status = 'in_review' WHERE id = $1`, fixture.issueID)
				body := map[string]any{"status": "agent_accepted", "title": "must not change", "suppress_run": true}
				if withDescription {
					body["description"] = "must not change"
				}
				response := writer.write(t, fixture.issueID, body, map[string]string{
					"X-Actor-Source": "task_token", "X-Agent-ID": fixture.agentID, "X-Task-ID": fixture.taskID,
				})
				if err := cancelDecisionForTest(testHandler, fixture); err != nil {
					t.Fatal(err)
				}
				stored, err := testHandler.Queries.GetDecisionRequest(context.Background(), db.GetDecisionRequestParams{
					WorkspaceID: fixture.issue.WorkspaceID, ID: fixture.decision.ID,
				})
				if err != nil {
					t.Fatal(err)
				}
				if stored.Status != "open" || stored.CancelReason.Valid {
					t.Fatalf("close returned HTTP %d; decision status=%s cancel_reason=%s; want open without cancellation", response.Code, stored.Status, stored.CancelReason.String)
				}
				if writer.name == "batch" {
					var result struct {
						Updated int `json:"updated"`
					}
					response.Want(http.StatusOK).JSON(&result)
					if result.Updated != 0 {
						t.Fatalf("blocked batch updated %d issues", result.Updated)
					}
				} else {
					response.Want(http.StatusConflict)
					if !strings.Contains(response.Text(), uuidToString(fixture.decision.ID)) {
						t.Fatalf("conflict must identify the open request: %s", response.Text())
					}
				}
				wantIssueStatus(t, fixture.issueID, "in_review")
				var title string
				dbfx.QueryRow(t, `SELECT title FROM issue WHERE id = $1`, fixture.issueID).Scan(&title)
				if title != fixture.issue.Title {
					t.Fatalf("rejected close changed title to %q", title)
				}
			})
		}
	}
}

func TestAgentCannotCloseIssueWithUndeliveredDecisionAnswer(t *testing.T) {
	createTestCustomStatus(t, "agent_accepted", "done")
	for _, writer := range issueWriters {
		for _, withDescription := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/description=%t", writer.name, withDescription), func(t *testing.T) {
				fixture := newAskedRecordFixture(t)
				recorded, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
				if err != nil {
					t.Fatal(err)
				}
				dbfx.Exec(t, `UPDATE issue SET status = 'in_review' WHERE id = $1`, fixture.issueID)
				body := map[string]any{"status": "agent_accepted", "suppress_run": true}
				if withDescription {
					body["description"] = "must not change"
				}
				response := writer.write(t, fixture.issueID, body, map[string]string{
					"X-Actor-Source": "task_token", "X-Agent-ID": fixture.agentID, "X-Task-ID": fixture.taskID,
				})
				if err := cancelDecisionForTest(testHandler, fixture); err != nil {
					t.Fatal(err)
				}
				request, err := testHandler.Queries.GetDecisionRequest(context.Background(), db.GetDecisionRequestParams{
					WorkspaceID: fixture.issue.WorkspaceID, ID: fixture.decision.ID,
				})
				if err != nil {
					t.Fatal(err)
				}
				answer, err := testHandler.Queries.GetDecisionAnswer(context.Background(), db.GetDecisionAnswerParams{
					WorkspaceID: fixture.issue.WorkspaceID, ID: recorded.Answer.ID,
				})
				if err != nil {
					t.Fatal(err)
				}
				if request.Status != "answered" || request.CancelReason.Valid || answer.WakeOutcome.String == "skipped_ineligible" || answer.WokenAt.Valid || answer.DisclaimedAt.Valid {
					t.Fatalf("close returned HTTP %d; decision status=%s cancel_reason=%s; answer wake_outcome=%s woken=%t disclaimed=%t; want answered with a live undelivered answer", response.Code, request.Status, request.CancelReason.String, answer.WakeOutcome.String, answer.WokenAt.Valid, answer.DisclaimedAt.Valid)
				}
				if writer.name == "batch" {
					var result struct {
						Updated int `json:"updated"`
					}
					response.Want(http.StatusOK).JSON(&result)
					if result.Updated != 0 {
						t.Fatalf("blocked batch updated %d issues", result.Updated)
					}
				} else {
					response.Want(http.StatusConflict)
				}
				wantIssueStatus(t, fixture.issueID, "in_review")
			})
		}
	}
}

func TestOpenDecisionStatusGuardBoundaries(t *testing.T) {
	createTestCustomStatus(t, "shipped", "done")
	createTestCustomStatus(t, "approved", "done")
	cases := []struct {
		name, actor, target, requestStatus string
		wantCode                           int
	}{
		{"agent done", "agent", "done", "open", http.StatusConflict},
		{"agent custom done", "agent", "shipped", "open", http.StatusConflict},
		{"member-only approval", "agent", "approved", "open", http.StatusForbidden},
		{"review stays allowed", "agent", "in_review", "open", http.StatusOK},
		{"explicit cancellation", "agent", "cancelled", "open", http.StatusOK},
		{"answered request awaiting wake", "agent", "done", "answered", http.StatusConflict},
		{"disclaimed answer", "agent", "done", "disclaimed", http.StatusOK},
		{"withdrawn request", "agent", "done", "cancelled", http.StatusOK},
		{"human override", "member", "done", "open", http.StatusOK},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newAskedRecordFixture(t)
			if testCase.requestStatus == "answered" || testCase.requestStatus == "disclaimed" {
				recorded, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
				if err != nil {
					t.Fatal(err)
				}
				if testCase.requestStatus == "disclaimed" {
					dbfx.Exec(t, `UPDATE decision_answer SET disclaimed_at = clock_timestamp() WHERE id = $1`, recorded.Answer.ID)
				}
			} else {
				dbfx.Exec(t, `UPDATE decision_request SET status = $2 WHERE id = $1`, fixture.decision.ID, testCase.requestStatus)
			}
			headers := map[string]string{}
			if testCase.actor == "agent" {
				headers = map[string]string{"X-Actor-Source": "task_token", "X-Agent-ID": fixture.agentID}
			}
			issueWriters[0].write(t, fixture.issueID, map[string]any{
				"status": testCase.target, "suppress_run": true,
			}, headers).Want(testCase.wantCode)
			wantStatus := testCase.target
			if testCase.wantCode != http.StatusOK {
				wantStatus = fixture.issue.Status
			}
			wantIssueStatus(t, fixture.issueID, wantStatus)
		})
	}
}

func TestOpenDecisionBlocksDefaultWorkflowHandoff(t *testing.T) {
	resetDecisionLease(t)
	// A Default stored by an earlier test predates agent_accepted; drop it so the
	// handoff below is validated against a Default built from the catalog.
	dbfx.Exec(t, `DELETE FROM issue_workflow WHERE workspace_id = $1 AND is_default`, testWorkspaceID)
	createTestCustomStatus(t, "agent_accepted", "done")
	fixture := newAskedRecordFixture(t)
	leadID := createHandlerTestAgent(t, "decision workflow lead", []byte("[]"))
	projectID := createWorkflowTestProject(t, "Decision workflow project")
	dbfx.Exec(t, `UPDATE project SET lead_type = 'agent', lead_id = $1 WHERE id = $2`, leadID, projectID)
	setColumnHandoff(t, projectID, "in_review", map[string]any{
		"handler": map[string]any{"type": "agent", "id": fixture.agentID}, "next_status_key": "agent_accepted",
	}).Want(http.StatusOK)
	setColumnHandoff(t, projectID, "agent_accepted", map[string]any{
		"handler": map[string]any{"type": "project_lead"},
	}).Want(http.StatusOK)
	dbfx.Exec(t, `UPDATE issue SET project_id = $2, status = 'in_review' WHERE id = $1`, fixture.issueID, projectID)
	tasksBefore := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, fixture.issueID)
	headers := map[string]string{"X-Actor-Source": "task_token", "X-Agent-ID": fixture.agentID, "X-Task-ID": fixture.taskID}
	body := map[string]any{"status": "agent_accepted"}
	issueWriters[0].write(t, fixture.issueID, body, headers).Want(http.StatusConflict)
	status, assigneeType, assigneeID := issueStatusAndAssignee(t, fixture.issueID)
	if status != "in_review" || assigneeType != "agent" || assigneeID != fixture.agentID {
		t.Fatalf("rejected workflow edge changed issue: %s %s %s", status, assigneeType, assigneeID)
	}
	if tasksAfter := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, fixture.issueID); tasksAfter != tasksBefore {
		t.Fatalf("rejected workflow edge dispatched a task: before=%d after=%d", tasksBefore, tasksAfter)
	}
	if err := cancelDecisionForTest(testHandler, fixture); err != nil {
		t.Fatal(err)
	}
	var requestStatus string
	dbfx.QueryRow(t, `SELECT status FROM decision_request WHERE id = $1`, fixture.decision.ID).Scan(&requestStatus)
	if requestStatus != "open" {
		t.Fatalf("rejected workflow edge cancelled the request: %s", requestStatus)
	}
	recorded, err := testHandler.createAskedDecisionRecord(fixture.recordRequest(), fixture.issue, fixture.recordInput())
	if err != nil {
		t.Fatal(err)
	}
	issueWriters[0].write(t, fixture.issueID, body, headers).Want(http.StatusConflict)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)
	dbfx.Exec(t, `UPDATE decision_answer SET wake_at = clock_timestamp() WHERE id = $1`, recorded.Answer.ID)
	dbfx.Exec(t, `UPDATE decision_intent SET sealed_at = clock_timestamp() WHERE id = $1`, fixture.intentID)
	_, runner := newDecisionRunnerFixture(t)
	decisionPass(t, runner)
	answer, err := testHandler.Queries.GetDecisionAnswer(context.Background(), db.GetDecisionAnswerParams{
		WorkspaceID: fixture.issue.WorkspaceID, ID: recorded.Answer.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !answer.WokenAt.Valid || answer.WakeOutcome.String != "run_enqueued" {
		t.Fatalf("answer not delivered before close: woken=%t outcome=%s", answer.WokenAt.Valid, answer.WakeOutcome.String)
	}
	issueWriters[0].write(t, fixture.issueID, body, headers).Want(http.StatusOK)
	status, assigneeType, assigneeID = issueStatusAndAssignee(t, fixture.issueID)
	if status != "agent_accepted" || assigneeType != "agent" || assigneeID != leadID {
		t.Fatalf("delivered decision did not release workflow edge: %s %s %s", status, assigneeType, assigneeID)
	}
}

func TestAgentCloseSerializesWithDecisionRequest(t *testing.T) {
	for _, writer := range issueWriters {
		for _, withDescription := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/description=%t", writer.name, withDescription), func(t *testing.T) {
				fixture := newAskedRecordFixture(t)
				dbfx.Exec(t, `UPDATE decision_request SET status = 'cancelled' WHERE id = $1`, fixture.decision.ID)
				body := map[string]any{"status": "done", "suppress_run": true}
				if withDescription {
					body["description"] = "must not change"
				}
				response := raceAgainst(t, func(tx pgx.Tx) {
					if _, err := db.New(tx).LockDecisionIssue(context.Background(), db.LockDecisionIssueParams{
						WorkspaceID: fixture.issue.WorkspaceID, ID: fixture.issue.ID,
					}); err != nil {
						t.Fatal(err)
					}
					if _, err := tx.Exec(context.Background(), `UPDATE decision_request SET status = 'open' WHERE id = $1`, fixture.decision.ID); err != nil {
						t.Fatal(err)
					}
				}, func() *testutil.Response {
					return writer.write(t, fixture.issueID, body, map[string]string{
						"X-Actor-Source": "task_token", "X-Agent-ID": fixture.agentID,
					})
				})
				if writer.name == "batch" {
					response.Want(http.StatusOK)
				} else {
					response.Want(http.StatusConflict)
				}
				wantIssueStatus(t, fixture.issueID, fixture.issue.Status)
			})
		}
	}
}

type preMergeDeadlockFixture struct {
	singleCallFixture
	projectID      string
	closeoutAgent  string
	secret         string
	installationID int64
	identifier     string
}

func newPreMergeDeadlockFixture(t *testing.T, installationID int64) preMergeDeadlockFixture {
	t.Helper()
	resetDecisionLease(t)
	setCardLint(t, "off")
	setDecisionAskPark(t, "on_wait")
	createTestCustomStatus(t, "agent_review", "started")
	createTestCustomStatus(t, "merged", "started")
	setWorkspacePRMergeStatusForTest(t, "merged")

	fixture := newSingleCallFixture(t)
	closeoutAgent := createHandlerTestAgent(t, "Closeout handler", []byte("[]"))
	projectID := createWorkflowTestProject(t, "Pre-merge deadlock project "+workflowTestSuffix())
	dbfx.Exec(t, `UPDATE project SET lead_type = 'member', lead_id = $1 WHERE id = $2`, fixture.humanID, projectID)

	steps := []map[string]any{
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": fixture.agentID}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": fixture.agentID}},
		{"status_key": "in_review", "handler": map[string]any{"type": "human_in_charge"}},
		{"status_key": "merged", "handler": map[string]any{"type": "agent", "id": closeoutAgent}},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": closeoutAgent}},
		{"status_key": "done"},
	}
	wf := createTestWorkflowSteps(t, "Pre-merge deadlock workflow "+workflowTestSuffix(), steps)
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	dbfx.Exec(t, `UPDATE issue SET project_id = $2, status = 'agent_review', creator_type = 'member', creator_id = $3, requested_by_id = $3 WHERE id = $1`, fixture.issueID, projectID, fixture.humanID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'agent_review' WHERE id = $1`, fixture.taskID)

	var prefix string
	var number int32
	dbfx.QueryRow(t, `SELECT w.issue_prefix, i.number FROM issue i JOIN workspace w ON w.id = i.workspace_id WHERE i.id = $1`, fixture.issueID).Scan(&prefix, &number)
	identifier := fmt.Sprintf("%s-%d", prefix, number)

	const secret = "pre-merge-deadlock-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	if _, err := testHandler.Queries.CreateGitHubInstallation(context.Background(), db.CreateGitHubInstallationParams{
		WorkspaceID:    parseUUID(testWorkspaceID),
		InstallationID: installationID,
		AccountLogin:   fmt.Sprintf("acct-%d", installationID),
		AccountType:    "User",
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		testPool.Exec(bg, `DELETE FROM decision_wait WHERE issue_id = $1`, fixture.issueID)
		testPool.Exec(bg, `DELETE FROM issue_pull_request WHERE issue_id = $1`, fixture.issueID)
		testPool.Exec(bg, `DELETE FROM github_pull_request WHERE workspace_id = $1 AND installation_id = $2`, testWorkspaceID, installationID)
		testPool.Exec(bg, `DELETE FROM github_installation WHERE workspace_id = $1 AND installation_id = $2`, testWorkspaceID, installationID)
	})
	return preMergeDeadlockFixture{
		singleCallFixture: fixture,
		projectID:         projectID,
		closeoutAgent:     closeoutAgent,
		secret:            secret,
		installationID:    installationID,
		identifier:        identifier,
	}
}

func (f preMergeDeadlockFixture) openCard(t *testing.T, class, decision string) string {
	t.Helper()
	// A merge ask is only legal on a ready PR (CHE-12075): green checks and an
	// independent review PASS. Draft PRs stay draft so the guard tests keep it.
	dbfx.Exec(t, `UPDATE github_pull_request SET checks_rollup_state = 'success', review_state = 'approved' WHERE installation_id = $1 AND state = 'open'`, f.installationID)
	stubLiveReadyPR(t, true, nil)
	ask := structuredDecisionAsk(f.issueID, f.sourceID, decision)
	ask.DefaultIfNoReply = "No action until you pick."
	body := map[string]any{
		"issue_id":         f.issueID,
		"for":              f.humanID,
		"ask":              ask,
		"footer":           "Next owner: none",
		"escalation_class": class,
	}
	var created struct {
		ID string `json:"id"`
	}
	testutil.Call(t, testHandler.RequestDecision, f.call(body)).Want(http.StatusCreated).JSON(&created)
	return created.ID
}

func TestIssueDecisionStatusGuardPreMergeCardAutoWithdrawnOnDefaultBranchPRMerge(t *testing.T) {
	f := newPreMergeDeadlockFixture(t, 91126401)
	firePRWebhook(t, f.secret, f.installationID, 42, f.identifier+": fix closeout deadlock", "Closes "+f.identifier, "feat/fix-deadlock", "opened")

	cardID := f.openCard(t, "product_direction", "Do you accept PR #42 for merge into main?")

	// Reviewer Agent A moves the issue into in_review, opening a decision_wait episode.
	issueWriters[0].write(t, f.issueID, map[string]any{"status": "in_review"}, map[string]string{
		"X-Actor-Source": "task_token", "X-Agent-ID": f.agentID, "X-Task-ID": f.taskID,
	}).Want(http.StatusOK)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, f.taskID)
	if openWaits := dbfx.Count(t, `SELECT count(*) FROM decision_wait WHERE issue_id = $1 AND closed_at IS NULL`, f.issueID); openWaits != 1 {
		t.Fatalf("open decision_wait rows = %d, want 1", openWaits)
	}

	// Human merges PR #42 into default branch main on GitHub.
	firePRWebhook(t, f.secret, f.installationID, 42, f.identifier+": fix closeout deadlock", "Closes "+f.identifier, "feat/fix-deadlock", "merged")

	status, assigneeType, assigneeID := issueStatusAndAssignee(t, f.issueID)
	if status != "merged" || assigneeType != "agent" || assigneeID != f.closeoutAgent {
		t.Fatalf("after PR merge: status=%s assignee=%s/%s, want merged agent/%s", status, assigneeType, assigneeID, f.closeoutAgent)
	}

	stored, err := testHandler.Queries.GetDecisionRequest(context.Background(), db.GetDecisionRequestParams{
		WorkspaceID: parseUUID(testWorkspaceID), ID: parseUUID(cardID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "cancelled" || stored.CancelReason.String != "agent_withdrawn" || stored.WithdrawReason != "superseded_by_pr_merge" || !stored.WithdrawnAt.Valid {
		t.Fatalf("pre-merge card after PR merge: status=%s cancel_reason=%q withdraw_reason=%q withdrawn_at=%v; want cancelled/agent_withdrawn/superseded_by_pr_merge",
			stored.Status, stored.CancelReason.String, stored.WithdrawReason, stored.WithdrawnAt)
	}
	if cancelComments := dbfx.Count(t, `SELECT count(*) FROM comment WHERE decision_request_id = $1 AND decision_comment_kind = 'cancel'`, cardID); cancelComments != 1 {
		t.Fatalf("cancel comments = %d, want 1", cancelComments)
	}
	if openWaits := dbfx.Count(t, `SELECT count(*) FROM decision_wait WHERE issue_id = $1 AND closed_at IS NULL`, f.issueID); openWaits != 0 {
		t.Fatalf("open decision_wait rows after PR merge = %d, want 0", openWaits)
	}
	var waitCloseReason string
	dbfx.QueryRow(t, `SELECT COALESCE(close_reason, '') FROM decision_wait WHERE issue_id = $1`, f.issueID).Scan(&waitCloseReason)
	if waitCloseReason != "superseded_by_pr_merge" {
		t.Fatalf("decision_wait close_reason = %q, want superseded_by_pr_merge", waitCloseReason)
	}

	// Ensure DecisionWorker does not enqueue a spurious resume run for Reviewer Agent A.
	_, runner := newDecisionRunnerFixture(t)
	decisionPass(t, runner)
	if reviewerQueued := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, f.issueID, f.agentID); reviewerQueued != 0 {
		t.Fatalf("reviewer queued runs after decisionPass = %d, want 0", reviewerQueued)
	}

	// Closeout Agent B claims its merged task and closes the issue to done without spawning a second card.
	var closeoutTaskID string
	dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued' ORDER BY created_at DESC LIMIT 1`, f.issueID, f.closeoutAgent).Scan(&closeoutTaskID)
	if closeoutTaskID == "" {
		t.Fatal("expected queued merged-step task for closeout agent")
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = clock_timestamp() WHERE id = $1`, closeoutTaskID)

	issueWriters[0].write(t, f.issueID, map[string]any{"status": "done", "suppress_run": true}, map[string]string{
		"X-Actor-Source": "task_token", "X-Agent-ID": f.closeoutAgent, "X-Task-ID": closeoutTaskID,
	}).Want(http.StatusOK)
	wantIssueStatus(t, f.issueID, "done")
	if totalCards := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, f.issueID); totalCards != 1 {
		t.Fatalf("decision_request count = %d, want 1 (no zombie card)", totalCards)
	}
}

func TestIssueDecisionStatusGuardKeepsNonMergeCardsOpenAfterPRMerge(t *testing.T) {
	cases := []struct {
		name       string
		class      string
		decision   string
		nonMain    bool
		secondOpen bool
	}{
		{name: "deploy card stays open", class: "deploy", decision: "Approve production deploy after PR #42 merges?"},
		{name: "irreversible card stays open", class: "irreversible", decision: "Approve irreversible table drop in PR #42?"},
		{name: "spend card stays open", class: "spend", decision: "Approve monthly API cap increase for PR #42?"},
		{name: "publish card stays open", class: "publish", decision: "Approve public blog post for PR #42?"},
		{name: "unrelated product_direction card stays open", class: "product_direction", decision: "Should archived projects return 404 or 403?"},
		{name: "non-default base branch leaves pre-merge card open", class: "product_direction", decision: "Do you accept PR #42 for merge into main?", nonMain: true},
		{name: "second open delivery PR leaves pre-merge card open", class: "product_direction", decision: "Do you accept PR #42 for merge into main?", secondOpen: true},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPreMergeDeadlockFixture(t, int64(91126410+index))
			firePRWebhook(t, f.secret, f.installationID, 42, f.identifier+": slice 1", "Closes "+f.identifier, "feat/slice-1", "opened")
			if tc.secondOpen {
				firePRWebhook(t, f.secret, f.installationID, 43, f.identifier+": slice 2", "Closes "+f.identifier, "feat/slice-2", "opened")
			}
			cardID := f.openCard(t, tc.class, tc.decision)
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, f.taskID)

			if tc.nonMain {
				payload := map[string]any{
					"action": "closed",
					"pull_request": map[string]any{
						"number":           42,
						"html_url":         "https://github.com/acme/widget/pull/42",
						"title":            f.identifier + ": slice 1",
						"body":             "Closes " + f.identifier,
						"state":            "closed",
						"draft":            false,
						"merged":           true,
						"merged_at":        "2026-04-29T00:00:00Z",
						"closed_at":        "2026-04-29T00:00:00Z",
						"merge_commit_sha": "merge42stack",
						"created_at":       "2026-04-28T00:00:00Z",
						"updated_at":       "2026-04-29T00:00:00Z",
						"head":             map[string]any{"ref": "feat/slice-1", "repo": githubRepositoryForTest("acme", "widget")},
						"base":             map[string]any{"ref": "feat/stack-parent"},
						"user":             map[string]any{"login": "octocat"},
					},
					"repository": map[string]any{
						"id": 424242, "full_name": "acme/widget", "fork": false, "name": "widget",
						"default_branch": "main",
						"owner":          map[string]any{"login": "acme"},
					},
					"installation": map[string]any{"id": f.installationID},
				}
				postSignedGitHubWebhook(t, f.secret, payload, "")
			} else {
				firePRWebhook(t, f.secret, f.installationID, 42, f.identifier+": slice 1", "Closes "+f.identifier, "feat/slice-1", "merged")
			}

			stored, err := testHandler.Queries.GetDecisionRequest(context.Background(), db.GetDecisionRequestParams{
				WorkspaceID: parseUUID(testWorkspaceID), ID: parseUUID(cardID),
			})
			if err != nil {
				t.Fatal(err)
			}
			if stored.Status != "open" || stored.CancelReason.Valid {
				t.Fatalf("card %s must stay open: status=%s cancel_reason=%q withdraw_reason=%q",
					tc.name, stored.Status, stored.CancelReason.String, stored.WithdrawReason)
			}
			if !tc.secondOpen {
				closeoutTask := dbfx.Task(t, f.closeoutAgent, testutil.Cols{
					"issue_id": f.issueID, "status": "running", "runtime_id": handlerTestRuntimeID(t), "workflow_step": "merged",
				})
				issueWriters[0].write(t, f.issueID, map[string]any{"status": "done", "suppress_run": true}, map[string]string{
					"X-Actor-Source": "task_token", "X-Agent-ID": f.closeoutAgent, "X-Task-ID": closeoutTask,
				}).Want(http.StatusConflict)
			}
		})
	}
}

// stubLiveReadyPR replaces the guard's GitHub read and PASS check for a test.
func stubLiveReadyPR(t *testing.T, pass bool, mutate func(*livePRState)) {
	t.Helper()
	prevProbe, prevPass := testHandler.livePRProbe, testHandler.livePRPass
	testHandler.livePRProbe = func(_ context.Context, pr db.GithubPullRequest) (livePRState, error) {
		live := livePRState{State: "open", HeadSHA: pr.HeadSha, ChecksOK: true}
		if mutate != nil {
			mutate(&live)
		}
		return live, nil
	}
	testHandler.livePRPass = func(context.Context, db.Issue, db.GithubPullRequest, string) bool { return pass }
	t.Cleanup(func() { testHandler.livePRProbe, testHandler.livePRPass = prevProbe, prevPass })
}

func TestRequestDecisionRefusesMergeAskOnUnreadyLinkedPR(t *testing.T) {
	cases := []struct {
		name   string
		mutate string
		live   func(*livePRState)
		pass   bool
		probe  func(context.Context, db.GithubPullRequest) (livePRState, error)
		want   int
	}{
		{name: "draft PR refused", mutate: `state = 'draft'`, pass: true, want: http.StatusUnprocessableEntity},
		{name: "failing checks refused", mutate: `checks_rollup_state = 'failure', review_state = 'approved'`, pass: true, want: http.StatusUnprocessableEntity},
		{name: "no review PASS in snapshot refused", mutate: `checks_rollup_state = 'success', review_state = ''`, pass: true, want: http.StatusUnprocessableEntity},
		{name: "live draft refused though snapshot ready", mutate: `checks_rollup_state = 'success', review_state = 'approved'`, live: func(l *livePRState) { l.Draft = true }, pass: true, want: http.StatusUnprocessableEntity},
		{name: "live head moved refused", mutate: `head_sha = 'abc123', checks_rollup_state = 'success', review_state = 'approved'`, live: func(l *livePRState) { l.HeadSHA = "deadbeef" }, pass: true, want: http.StatusUnprocessableEntity},
		{name: "live checks red refused", mutate: `checks_rollup_state = 'success', review_state = 'approved'`, live: func(l *livePRState) { l.ChecksOK, l.Checks = false, "ci is failure" }, pass: true, want: http.StatusUnprocessableEntity},
		{name: "no independent PASS on exact head refused", mutate: `checks_rollup_state = 'success', review_state = 'approved'`, pass: false, want: http.StatusUnprocessableEntity},
		{name: "unreadable GitHub fails closed", mutate: `checks_rollup_state = 'success', review_state = 'approved'`, pass: true, probe: func(context.Context, db.GithubPullRequest) (livePRState, error) {
			return livePRState{}, errors.New("boom")
		}, want: http.StatusUnprocessableEntity},
		{name: "ready PR accepted", mutate: `checks_rollup_state = 'success', review_state = 'approved'`, pass: true, want: http.StatusCreated},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPreMergeDeadlockFixture(t, int64(91126500+index))
			firePRWebhook(t, f.secret, f.installationID, 77, f.identifier+": slice", "Closes "+f.identifier, "feat/slice", "opened")
			dbfx.Exec(t, `UPDATE github_pull_request SET `+tc.mutate+` WHERE installation_id = $1 AND pr_number = 77`, f.installationID)
			stubLiveReadyPR(t, tc.pass, tc.live)
			if tc.probe != nil {
				testHandler.livePRProbe = tc.probe
			}
			ask := structuredDecisionAsk(f.issueID, f.sourceID, "Do you accept PR #77 for merge into main?")
			ask.DefaultIfNoReply = "No action until you pick."
			body := map[string]any{"issue_id": f.issueID, "for": f.humanID, "ask": ask, "footer": "Next owner: none", "escalation_class": "product_direction"}
			testutil.Call(t, testHandler.RequestDecision, f.call(body)).Want(tc.want)
		})
	}
}
