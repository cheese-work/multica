package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/designguard"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func recordNonPRAuthorRoundTask(t *testing.T, issueID, agentID, step, role string, at time.Time) string {
	t.Helper()
	var runtimeID, model string
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, agentID).Scan(&runtimeID, &model)
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"issue_id":      issueID,
		"runtime_id":    runtimeID,
		"status":        "completed",
		"workflow_step": step,
		"applied_model": model,
		"created_at":    at,
		"dispatched_at": at,
		"started_at":    at,
		"completed_at":  at.Add(time.Second),
	})
	dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     issueID,
		"actor_type":   "agent",
		"actor_id":     agentID,
		"action":       "workflow_role",
		"details": mustJSON(t, map[string]string{
			"task_id":  taskID,
			"agent_id": agentID,
			"role":     role,
			"status":   step,
		}),
		"created_at": at,
	})
	return taskID
}

// CHE-11089: On non-PR issues where all 3 labs participated in earlier
// superseded rounds, lab exclusion scopes to the active candidate round while
// retaining full lifetime individual author exclusion (authorIDs).
func TestReviewerHandler_NonPR3LabSupersededRoundsScopeToActiveCandidate(t *testing.T) {
	t.Setenv("MULTICA_VOTE_GATE_LABS", mustJSON(t, map[string]string{
		"claude/claude-sonnet-5-5": "anthropic",
		"codex/gpt-5.5":            "openai",
		"gemini/gemini-3":          "google",
	}))
	createTestCustomStatus(t, statusNeedDecision, "started")

	openaiAuthor1 := reviewerAgent(t, "codex", "gpt-5.5")
	googleAuthor1 := reviewerAgent(t, "gemini", "gemini-3")
	anthropicAuthor := reviewerAgent(t, "claude", "claude-sonnet-5-5")

	anthropicReviewer := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	openaiReviewer2 := reviewerAgent(t, "codex", "gpt-5.5")

	// List lifetime prior authors and same-lab reviewer ahead of openaiReviewer2 so
	// pickReviewer proves every invalid candidate is skipped before selecting openaiReviewer2.
	c := newFixedAgentReviewCase(t, anthropicAuthor, anthropicReviewer,
		openaiAuthor1, googleAuthor1, anthropicReviewer, openaiReviewer2)

	base := time.Now().Add(-30 * time.Minute)
	issueID := dbfx.Issue(t, "feat(workflow): non-pr multi-round candidate "+workflowTestSuffix(), testutil.Cols{
		"project_id": c.projectID,
		"status":     "in_progress",
		"created_at": base,
	})

	// Round 1 (superseded): OpenAI author worked, submitted to agent_review, and got changes requested.
	recordNonPRAuthorRoundTask(t, issueID, openaiAuthor1, "in_progress", "agent", base.Add(1*time.Minute))
	dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     issueID,
		"actor_type":   "agent",
		"actor_id":     googleAuthor1,
		"action":       "review_changes_requested",
		"details":      `{"pull_request_id":"","head_sha":""}`,
		"created_at":   base.Add(3 * time.Minute),
	})
	dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     issueID,
		"actor_type":   "agent",
		"actor_id":     googleAuthor1,
		"action":       "status_changed",
		"details":      `{"from":"agent_review","to":"in_progress"}`,
		"created_at":   base.Add(3 * time.Minute),
	})

	// Round 2 (superseded): Google author worked, submitted to agent_review, and got changes requested.
	recordNonPRAuthorRoundTask(t, issueID, googleAuthor1, "in_progress", "agent", base.Add(5*time.Minute))
	dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     issueID,
		"actor_type":   "agent",
		"actor_id":     anthropicReviewer,
		"action":       "review_changes_requested",
		"details":      `{"pull_request_id":"","head_sha":""}`,
		"created_at":   base.Add(7 * time.Minute),
	})
	dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     issueID,
		"actor_type":   "agent",
		"actor_id":     anthropicReviewer,
		"action":       "status_changed",
		"details":      `{"from":"agent_review","to":"in_progress"}`,
		"created_at":   base.Add(7 * time.Minute),
	})

	// Round 3 (active candidate): Anthropic author worked at the exact reset timestamp (>= round_start).
	r3TaskID := recordNonPRAuthorRoundTask(t, issueID, anthropicAuthor, "in_progress", "agent", base.Add(7*time.Minute))

	// Lifetime individual author exclusion holds for Round 1 and Round 2 authors.
	for _, priorAuthor := range []string{openaiAuthor1, googleAuthor1} {
		wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
			"status":           statusAgentReview,
			"handoff_assignee": overrideTo(priorAuthor),
		}), issueID, "in_progress", "author of this issue")
	}
	// Active-round lab exclusion holds for another Anthropic reviewer.
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
		"status":           statusAgentReview,
		"handoff_assignee": overrideTo(anthropicReviewer),
	}), issueID, "in_progress", "anthropic")

	// Cross-lab reviewer from OpenAI (who did not author this issue) qualifies!
	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != openaiReviewer2 {
		t.Fatalf("issue = (%s, %s, %s), want (%s, agent, %s); r3Task=%s", status, typ, id, statusAgentReview, openaiReviewer2, r3TaskID)
	}

	// Verdict-time independence on a `reviewer` step also honors active-round labs + lifetime self-review.
	wf := createTestWorkflowSteps(t, "NonPR Verdict "+workflowTestSuffix(), reviewLoopSteps)
	dbfx.Exec(t, `UPDATE issue_workflow SET steps = (
		SELECT jsonb_agg(CASE WHEN s->>'status_key' = 'agent_review' THEN s || '{"handler":{"type":"reviewer"}}'::jsonb ELSE s END ORDER BY o)
		FROM jsonb_array_elements(steps) WITH ORDINALITY AS e(s, o)) WHERE id = $1`, wf.ID)
	setProjectWorkflow(t, c.projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	// Prior OpenAI author attempting PASS on agent_review is refused as self-review.
	priorReviewerRun := recordNonPRAuthorRoundTask(t, issueID, openaiAuthor1, statusAgentReview, "reviewer", base.Add(10*time.Minute))
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running' WHERE id = $1`, priorReviewerRun)
	dbfx.Exec(t, `UPDATE issue SET status = $2, assignee_type = 'agent', assignee_id = $3 WHERE id = $1`, issueID, statusAgentReview, openaiAuthor1)
	refused := agentUpdateIssue(t, issueID, openaiAuthor1, priorReviewerRun, map[string]any{"status": "in_review"})
	refused.Want(http.StatusConflict)
	if !strings.Contains(refused.Text(), designguard.CodeSelfReview) {
		t.Fatalf("prior author verdict body = %s, want %s", refused.Text(), designguard.CodeSelfReview)
	}

	// Distinct OpenAI reviewer signing PASS on Round 3 succeeds.
	validReviewerRun := recordNonPRAuthorRoundTask(t, issueID, openaiReviewer2, statusAgentReview, "reviewer", base.Add(11*time.Minute))
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running' WHERE id = $1`, validReviewerRun)
	dbfx.Exec(t, `UPDATE issue SET status = $2, assignee_type = 'agent', assignee_id = $3 WHERE id = $1`, issueID, statusAgentReview, openaiReviewer2)
	agentUpdateIssue(t, issueID, openaiReviewer2, validReviewerRun, map[string]any{"status": "in_review"}).Want(http.StatusOK)

	// Fail-closed: if the issue returns to in_progress and re-enters review with ZERO new author runs,
	// author lab exclusion must NOT become empty.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'cancelled' WHERE issue_id = $1 AND status = 'queued'`, issueID)
	dbfx.Exec(t, `UPDATE issue SET status = 'in_progress' WHERE id = $1`, issueID)
	dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     issueID,
		"actor_type":   "member",
		"actor_id":     testUserID,
		"action":       "status_changed",
		"details":      `{"from":"in_review","to":"in_progress"}`,
		"created_at":   time.Now().Add(time.Minute),
	})
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{
		"status":           statusAgentReview,
		"handoff_assignee": overrideTo(anthropicReviewer),
	}), issueID, "in_progress", "anthropic")
}

// CHE-11089 + Decision 43020a1c-3409-4c71-9fc5-62a2c7e643ac:
// When all available labs contributed to the active candidate round, keep the
// independent-review gate: member/preview moves refuse with reason_code
// "all_labs_contributed", and an agent move into agent_review parks the issue
// in blocked with blocked_reason = "all_labs_contributed" (never routing to
// human in_review or looping).
func TestReviewerHandler_AllLabsContributedBlocksWithExplicitReason(t *testing.T) {
	openaiAuthor := reviewerAgent(t, "codex", "gpt-5.5")
	googleAuthor := reviewerAgent(t, "gemini", "gemini-3")
	anthropicAuthor := reviewerAgent(t, "claude", "claude-sonnet-5-5")

	openaiReviewer := reviewerAgent(t, "codex", "gpt-5.5")
	googleReviewer := reviewerAgent(t, "gemini", "gemini-3")
	anthropicReviewer := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	blockedHandler := reviewerAgent(t, "codex", "gpt-5.5")

	c := newFixedAgentReviewCase(t, anthropicAuthor, openaiReviewer,
		openaiReviewer, googleReviewer, anthropicReviewer)
	setColumnHandoff(t, c.projectID, "blocked", handToAgent(blockedHandler, "Handle blocked issue.")).Want(http.StatusOK)

	now := time.Now().Add(-5 * time.Minute)
	issueID := dbfx.Issue(t, "feat(workflow): genuine all-lab active round "+workflowTestSuffix(), testutil.Cols{
		"project_id":    c.projectID,
		"status":        "in_progress",
		"assignee_type": "agent",
		"assignee_id":   anthropicAuthor,
		"created_at":    now,
	})
	recordNonPRAuthorRoundTask(t, issueID, openaiAuthor, "in_progress", "agent", now.Add(10*time.Second))
	recordNonPRAuthorRoundTask(t, issueID, googleAuthor, "in_progress", "agent", now.Add(20*time.Second))
	var runtimeID, model string
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, anthropicAuthor).Scan(&runtimeID, &model)
	actingRun := dbfx.Task(t, anthropicAuthor, testutil.Cols{
		"issue_id":            issueID,
		"runtime_id":          runtimeID,
		"originator_user_id":  testUserID,
		"accountable_user_id": testUserID,
		"originator_source":   "trigger_owner",
		"status":              "running",
		"workflow_step":       "in_progress",
		"applied_model":       model,
		"created_at":          now.Add(30 * time.Second),
		"dispatched_at":       now.Add(30 * time.Second),
		"started_at":          now.Add(30 * time.Second),
	})
	dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     issueID,
		"actor_type":   "agent",
		"actor_id":     anthropicAuthor,
		"action":       "workflow_role",
		"details": mustJSON(t, map[string]string{
			"task_id":  actingRun,
			"agent_id": anthropicAuthor,
			"role":     "agent",
			"status":   "in_progress",
		}),
		"created_at": now.Add(30 * time.Second),
	})

	// Member move refuses with 409 review_independence and reason_code = "all_labs_contributed".
	wantReviewerRefusal(t, updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}),
		issueID, "in_progress", `"reason_code":"all_labs_contributed"`, "all_labs_contributed")

	// Agent move to agent_review parks cleanly in blocked (never in_review) with blocked_reason = "all_labs_contributed".
	agentUpdateIssue(t, issueID, anthropicAuthor, actingRun, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	status, typ, id := issueStatusAndAssignee(t, issueID)
	if status != "blocked" || typ != "agent" || id != blockedHandler {
		t.Fatalf("issue after all-lab agent_review = (%s, %s, %s), want (blocked, agent, %s)", status, typ, id, blockedHandler)
	}
	var blockedReason string
	dbfx.QueryRow(t, `SELECT COALESCE(metadata->>'blocked_reason', '') FROM issue WHERE id = $1`, issueID).Scan(&blockedReason)
	if blockedReason != "all_labs_contributed" {
		t.Fatalf("metadata.blocked_reason = %q, want all_labs_contributed", blockedReason)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'review_all_labs_contributed'`, issueID); n != 1 {
		t.Fatalf("review_all_labs_contributed activity rows = %d, want 1", n)
	}
	queuedFirst := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, issueID, blockedHandler)
	if queuedFirst != 1 {
		t.Fatalf("blocked handler queued runs on first park = %d, want 1", queuedFirst)
	}

	// Cancel the queued blocked task, move back to in_progress without a new round reset,
	// and verify a repeat all-lab agent_review attempt suppresses duplicate blocked-handler dispatch.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'cancelled' WHERE issue_id = $1 AND status = 'queued'`, issueID)
	dbfx.Exec(t, `UPDATE issue SET status = 'in_progress', assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, anthropicAuthor)
	dbfx.Exec(t, `UPDATE agent_task_queue SET workflow_step = 'in_progress' WHERE id = $1`, actingRun)
	agentUpdateIssue(t, issueID, anthropicAuthor, actingRun, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
		t.Fatalf("repeat status = %q, want blocked", status)
	}
	if queuedRepeat := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, issueID, blockedHandler); queuedRepeat != 0 {
		t.Fatalf("repeat all-lab park queued %d runs, want 0 (suppressed)", queuedRepeat)
	}
}

// CHE-11089: Paused-project issues surface project_paused: true across issue/board
// APIs, hide active wakeup badges, classify under paused wakeups, and are excluded
// from idle_started_guard and stalled-WIP step_watchdog until resumed.
func TestPausedProjectBoardDiagnosticsAndGuardExclusion(t *testing.T) {
	idleGuardSetting(t, `{"mode":"shadow"}`)
	wf := newWatchdogFixture(t)

	pausedProjectID := dbfx.Project(t, "Paused board project", testutil.Cols{"status": "paused", "workflow_id": wf.workflowID})
	activeProjectID := wf.projectID

	pausedIdleIssue := dbfx.Issue(t, "paused idle issue", testutil.Cols{
		"project_id":    pausedProjectID,
		"status":        "in_progress",
		"assignee_type": "agent",
		"assignee_id":   wf.agentID,
	})
	activeIdleIssue := dbfx.Issue(t, "active idle issue", testutil.Cols{
		"project_id":    activeProjectID,
		"status":        "in_progress",
		"assignee_type": "agent",
		"assignee_id":   wf.agentID,
	})
	for _, id := range []string{pausedIdleIssue, activeIdleIssue} {
		dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '6 hours' WHERE id = $1`, id)
		task := dbfx.Task(t, wf.agentID, testutil.Cols{"issue_id": id, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
		dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '5 hours', completed_at = now() - interval '5 hours' WHERE id = $1`, task)
		dbfx.Insert(t, "issue_wakeup", testutil.Cols{
			"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": id, "agent_id": wf.agentID,
			"created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "continuous",
			"event_types": testutil.Raw(`ARRAY['comment.created']`), "filter_actor_type": "member", "filter_actor_id": testUserID,
		})
	}

	pausedStalledIssue := wf.stalledIssue(t, 26*time.Hour, 1, testutil.Cols{"project_id": pausedProjectID})
	activeStalledIssue := wf.stalledIssue(t, 26*time.Hour, 1, testutil.Cols{"project_id": activeProjectID})

	// 1. GET /api/issues/{id} exposes project_paused: true on paused project, omits on active.
	var pausedDetail, activeDetail map[string]any
	testutil.Call(t, testHandler.GetIssue, withURLParam(newRequest(http.MethodGet, "/api/issues/"+pausedIdleIssue, nil), "id", pausedIdleIssue)).Want(http.StatusOK).JSON(&pausedDetail)
	if pausedDetail["project_paused"] != true {
		t.Fatalf("GET /api/issues/{id} on paused project returned project_paused = %v, want true", pausedDetail["project_paused"])
	}
	activeRaw := testutil.Call(t, testHandler.GetIssue, withURLParam(newRequest(http.MethodGet, "/api/issues/"+activeIdleIssue, nil), "id", activeIdleIssue)).Want(http.StatusOK)
	activeRaw.JSON(&activeDetail)
	if _, present := activeDetail["project_paused"]; present {
		t.Fatalf("GET /api/issues/{id} on active project emitted project_paused: %s", activeRaw.Text())
	}

	// 2. GET /api/issues?open_only=true and POST /api/issues/table/rows expose project_paused: true.
	var openList struct {
		Issues []map[string]any `json:"issues"`
	}
	testutil.Call(t, testHandler.ListIssues, newRequest(http.MethodGet, "/api/issues?open_only=true", nil)).Want(http.StatusOK).JSON(&openList)
	foundPausedInList := false
	for _, item := range openList.Issues {
		if item["id"] == pausedIdleIssue {
			foundPausedInList = true
			if item["project_paused"] != true {
				t.Fatalf("ListIssues open_only returned project_paused = %v for paused-project issue", item["project_paused"])
			}
		}
		if item["id"] == activeIdleIssue && item["project_paused"] == true {
			t.Fatal("ListIssues open_only returned project_paused = true for active-project issue")
		}
	}
	if !foundPausedInList {
		t.Fatal("pausedIdleIssue missing from ListIssues open_only")
	}

	var tableResp struct {
		Rows []struct {
			Issue map[string]any `json:"issue"`
		} `json:"rows"`
	}
	testutil.Call(t, testHandler.ListIssueTableRows, newRequest(http.MethodPost, "/api/issues/table/rows", issueTableRowsRequest{
		Query: issueTableQuerySpec{
			Scope:   issueTableScope{Kind: "workspace"},
			Filters: issueTableFiltersRequest{ProjectStatuses: []string{"paused"}},
			Sort:    issueTableSortRequest{Field: "title", Direction: "asc"},
		},
		Group: issueTableGroupSpec{Kind: "none"},
		Page:  issueTablePageRequest{Limit: 50},
	})).Want(http.StatusOK).JSON(&tableResp)
	foundInTable := false
	for _, r := range tableResp.Rows {
		if r.Issue["id"] == pausedIdleIssue {
			foundInTable = true
			if r.Issue["project_paused"] != true {
				t.Fatalf("ListIssueTableRows on paused project = %+v, want project_paused = true", r.Issue)
			}
		}
	}
	if !foundInTable {
		t.Fatal("pausedIdleIssue missing from ListIssueTableRows")
	}

	// 3. IssueToMapResolved sets project_paused = true only while paused.
	pausedDBIssue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(pausedIdleIssue))
	if err != nil {
		t.Fatal(err)
	}
	if got := service.IssueToMapResolved(context.Background(), testHandler.Queries, pausedDBIssue, "TEST")["project_paused"]; got != true {
		t.Fatalf("IssueToMapResolved project_paused = %v, want true", got)
	}

	// 4. Wakeup summary rows exclude paused projects and workspace wakeups classify them as paused.
	summaryRows, err := testHandler.Queries.ListWorkspaceWakeupSummaryRows(context.Background(), db.ListWorkspaceWakeupSummaryRowsParams{
		WorkspaceID: parseUUID(testWorkspaceID),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range summaryRows {
		if uuidToString(r.IssueID) == pausedIdleIssue {
			t.Fatal("ListWorkspaceWakeupSummaryRows included a wakeup from a paused project")
		}
	}
	var pausedWakeups struct {
		Items []struct {
			IssueID string `json:"issue_id"`
		} `json:"items"`
	}
	rawWakeups := testutil.Call(t, testHandler.ListWorkspaceWakeups, newRequest(http.MethodGet, "/api/wakeups?scope=paused", nil)).Want(http.StatusOK).Text()
	if err := json.Unmarshal([]byte(rawWakeups), &pausedWakeups); err != nil {
		t.Fatal(err)
	}
	inPausedScope := false
	for _, item := range pausedWakeups.Items {
		if item.IssueID == pausedIdleIssue {
			inPausedScope = true
		}
	}
	if !inPausedScope {
		t.Fatalf("GET /api/wakeups?scope=paused did not include paused-project wakeup: %s", rawWakeups)
	}

	// 5. idle_started_guard and step_watchdog exclude paused-project issues while detecting active ones.
	findings, err := testHandler.checkIdleStartedIssues(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sawPausedIdle, sawActiveIdle := false, false
	for _, f := range findings {
		if uuidToString(f.IssueID) == pausedIdleIssue {
			sawPausedIdle = true
		}
		if uuidToString(f.IssueID) == activeIdleIssue {
			sawActiveIdle = true
		}
	}
	if sawPausedIdle {
		t.Fatal("idle_started_guard flagged an issue belonging to a paused project")
	}
	if !sawActiveIdle {
		t.Fatal("idle_started_guard missed the active-project control issue")
	}
	if _, ok := candidateFor(t, pausedStalledIssue); ok {
		t.Fatal("step_watchdog selected a stalled issue belonging to a paused project")
	}
	if _, ok := candidateFor(t, activeStalledIssue); !ok {
		t.Fatal("step_watchdog missed the active-project control issue")
	}

	// 6. Resume project -> in_progress: project_paused clears and guards resume cleanly.
	dbfx.Exec(t, `UPDATE project SET status = 'in_progress' WHERE id = $1`, pausedProjectID)
	var resumedDetail map[string]any
	testutil.Call(t, testHandler.GetIssue, withURLParam(newRequest(http.MethodGet, "/api/issues/"+pausedIdleIssue, nil), "id", pausedIdleIssue)).Want(http.StatusOK).JSON(&resumedDetail)
	if _, present := resumedDetail["project_paused"]; present {
		t.Fatalf("GET /api/issues/{id} kept project_paused = %v after project resumed to in_progress", resumedDetail["project_paused"])
	}
	findingsAfter, err := testHandler.checkIdleStartedIssues(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	resumedIdleDetected := false
	for _, f := range findingsAfter {
		if uuidToString(f.IssueID) == pausedIdleIssue {
			resumedIdleDetected = true
		}
	}
	if !resumedIdleDetected {
		t.Fatal("idle_started_guard did not resume checking the issue after project returned to in_progress")
	}
	if _, ok := candidateFor(t, pausedStalledIssue); !ok {
		t.Fatal("step_watchdog did not resume checking the issue after project returned to in_progress")
	}
}
