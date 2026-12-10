package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func configureWorkspaceRoutingAgentForTest(t *testing.T, agentID string) {
	t.Helper()
	var prev []byte
	dbfx.QueryRow(t, `SELECT COALESCE(settings, '{}'::jsonb) FROM workspace WHERE id=$1`, testWorkspaceID).Scan(&prev)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $2::jsonb WHERE id=$1`, testWorkspaceID, string(prev))
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{background_agents}', jsonb_build_object('routing', jsonb_build_object('agent_id', $2::text))) WHERE id=$1`, testWorkspaceID, agentID)
}

func routingRunSkipIssue(t *testing.T, status string) (string, string) {
	t.Helper()
	issueID := dbfx.Issue(t, "routing-skip", testutil.Cols{"status": status})
	agentID := createHandlerTestAgent(t, "routing skip agent", nil)
	dbfx.Exec(t, `UPDATE issue SET assignee_type='agent', assignee_id=$2 WHERE id=$1`, issueID, agentID)
	configureWorkspaceRoutingAgentForTest(t, agentID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id=$1`, issueID)
	})
	return issueID, agentID
}

func newRoutingWorkflowProject(t *testing.T, slug string) (projectID, stepAgent, routingAgent string) {
	t.Helper()
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	createTestCustomStatus(t, "need_decision", "started")
	stepAgent = seededReadyAgentID(t)
	runtime := dbfx.Runtime(t, slug, testutil.Cols{"workspace_id": testWorkspaceID})
	dbfx.Exec(t, `UPDATE agent_runtime SET status = 'online', last_seen_at = now() WHERE id=$1`, runtime)
	routingAgent = dbfx.Agent(t, slug+"-routing", runtime, testutil.Cols{"workspace_id": testWorkspaceID, "visibility": "workspace"})
	// Start from clean settings (no blocked_run_skip / run_guards assumption) so
	// fresh-workspace portability is tested directly.
	setWorkspaceSettings(t, `{}`)
	configureWorkspaceRoutingAgentForTest(t, routingAgent)

	wf := createTestWorkflowSteps(t, "Routing skip "+slug+" "+workflowTestSuffix(), []map[string]any{
		{"status_key": "todo"},
		{"status_key": "in_progress"},
		{"status_key": "need_decision"},
		{"status_key": "blocked"},
		{"status_key": "done"},
	})
	projectID = createWorkflowTestProject(t, "Routing skip project "+slug)
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
	for _, st := range []string{"todo", "in_progress", "need_decision", "blocked"} {
		setColumnHandoff(t, projectID, st, handToAgent(stepAgent, "Handle "+st)).Want(http.StatusOK)
	}
	return projectID, stepAgent, routingAgent
}

func TestIsRoutingTaskUsesConfiguredWorkspaceAgent(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	issueID, agentID := routingRunSkipIssue(t, "blocked")
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := service.IsRoutingTask(context.Background(), testHandler.Queries, issue, parseUUID(agentID)); err != nil || !got {
		t.Fatal("configured routing agent was not recognized")
	}
	if got, err := service.IsRoutingTask(context.Background(), testHandler.Queries, issue, parseUUID(createHandlerTestAgent(t, "other routing agent", nil))); err != nil || got {
		t.Fatal("unconfigured agent was recognized as the routing task")
	}
}

func TestRoutingTaskRunIsForcedFresh(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	t.Run("EnqueueIssueRunInTx", func(t *testing.T) {
		issueID, _ := routingRunSkipIssue(t, "todo")
		issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := testPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		q := testHandler.Queries.WithTx(tx)
		taskID, _, err := testHandler.TaskService.TxScoped(q).EnqueueIssueRunInTx(ctx, q, issue, pgtype.UUID{}, pgtype.UUID{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var forceFresh bool
		if err := tx.QueryRow(ctx, `SELECT force_fresh_session FROM agent_task_queue WHERE id=$1`, taskID).Scan(&forceFresh); err != nil {
			t.Fatal(err)
		}
		if !forceFresh {
			t.Fatal("routing task did not set force_fresh_session in EnqueueIssueRunInTx")
		}
	})

	t.Run("EnqueueTaskForIssueWithHandoff", func(t *testing.T) {
		issueID, agentID := routingRunSkipIssue(t, "todo")
		runtimeID := handlerTestRuntimeID(t)
		dbfx.Exec(t, `UPDATE agent SET runtime_id=$2 WHERE id=$1`, agentID, runtimeID)
		issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
		if err != nil {
			t.Fatal(err)
		}
		task, err := testHandler.TaskService.EnqueueTaskForIssueWithHandoff(ctx, issue, "route it", pgtype.UUID{})
		if err != nil {
			t.Fatal(err)
		}
		if !task.ForceFreshSession {
			t.Fatal("routing task did not set force_fresh_session in EnqueueTaskForIssueWithHandoff")
		}
	})
}

func TestRedundantRoutingRunReasonSkipsOpenDecisionOnly(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	issueID, agentID := routingRunSkipIssue(t, "need_decision")
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if reason, err := testHandler.redundantRoutingRunReason(ctx, testHandler.Queries, issue); err != nil || reason != "" {
		t.Fatalf("without an open decision: reason=%q err=%v", reason, err)
	}
	sessionID := dbfx.ChatSession(t, agentID)
	dbfx.Insert(t, "decision_request", testutil.Cols{
		"workspace_id": testWorkspaceID, "issue_id": issueID, "asking_agent_id": agentID,
		"human_user_id": testUserID, "chat_session_id": sessionID, "escalation_class": "reversible",
		"origin": "asked", "status": "open",
	})
	issue, err = testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if reason, err := testHandler.redundantRoutingRunReason(ctx, testHandler.Queries, issue); err != nil || reason != "open_decision" {
		t.Fatalf("with an open decision: reason=%q err=%v", reason, err)
	}
}

func TestRedundantRoutingRunReasonSkipsBlockedIssueWithActiveBlocker(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	issueID, _ := routingRunSkipIssue(t, "blocked")
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if reason, err := testHandler.redundantRoutingRunReason(ctx, testHandler.Queries, issue); err != nil || reason != "" {
		t.Fatalf("without an active blocker: reason=%q err=%v", reason, err)
	}
	blockerID := dbfx.Issue(t, "active blocker", testutil.Cols{"status": "in_progress"})
	dbfx.Exec(t, `INSERT INTO issue_blocker (workspace_id, issue_id, blocker_issue_id, created_by_type, created_by_id) VALUES ($1, $2, $3, 'member', $4)`, testWorkspaceID, issueID, blockerID, testUserID)
	issue, err = testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if reason, err := testHandler.redundantRoutingRunReason(ctx, testHandler.Queries, issue); err != nil || reason != "active_blocker" {
		t.Fatalf("with an active blocker: reason=%q err=%v", reason, err)
	}
}

func TestRedundantRoutingRunReasonSkipsBlockedIssueWithActiveWakeup(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	issueID, agentID := routingRunSkipIssue(t, "blocked")
	targetID := dbfx.Issue(t, "blocked wakeup target", testutil.Cols{"status": "in_progress"})
	dbfx.Exec(t, `UPDATE issue SET metadata=$2::jsonb WHERE id=$1`, issueID, `{"blocked_on":"issue:`+targetID+`"}`)
	dbfx.Exec(t, `INSERT INTO issue_wakeup (id, workspace_id, issue_id, agent_id, created_by, instruction, kind, mode, condition, expires_at, on_timeout)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, 'continue', 'event', 'once', $5::jsonb, now() + interval '2 days', 'wake')`,
		testWorkspaceID, issueID, agentID, testUserID, `{"type":"other_issue","issue_id":"`+targetID+`","state":"done"}`)
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if reason, err := testHandler.redundantRoutingRunReason(ctx, testHandler.Queries, issue); err != nil || reason != "active_wakeup" {
		t.Fatalf("with an active continuation wakeup: reason=%q err=%v", reason, err)
	}
}

func TestRoutingStatusWriteSkipsNeedDecisionWithOpenDecisionAndDispatchesWithoutOne(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	projectID, stepAgent, routingAgent := newRoutingWorkflowProject(t, "status-need-decision")

	t.Run("missing decision routes normally", func(t *testing.T) {
		issueID := dbfx.Issue(t, "need-decision-normal", testutil.Cols{
			"status": "in_progress", "project_id": projectID, "assignee_type": "agent", "assignee_id": stepAgent,
		})
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id=$1`, issueID) })

		updateIssueForTest(t, issueID, map[string]any{"status": "need_decision"}).Want(http.StatusOK)
		if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status IN ('queued','dispatched') AND force_fresh_session`, issueID, routingAgent); got != 1 {
			t.Fatalf("expected 1 fresh routing task without open decision, got %d", got)
		}
	})

	t.Run("open decision skips routing run on status write", func(t *testing.T) {
		issueID := dbfx.Issue(t, "need-decision-skip", testutil.Cols{
			"status": "in_progress", "project_id": projectID, "assignee_type": "agent", "assignee_id": stepAgent,
		})
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id=$1`, issueID) })

		sessionID := dbfx.ChatSession(t, stepAgent)
		dbfx.Insert(t, "decision_request", testutil.Cols{
			"workspace_id": testWorkspaceID, "issue_id": issueID, "asking_agent_id": stepAgent,
			"human_user_id": testUserID, "chat_session_id": sessionID, "escalation_class": "reversible",
			"origin": "asked", "status": "open",
		})

		updateIssueForTest(t, issueID, map[string]any{"status": "need_decision"}).Want(http.StatusOK)
		if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1`, issueID); got != 0 {
			t.Fatalf("expected 0 task rows when open decision exists, got %d", got)
		}
		var state, skipReason string
		dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE issue_id=$1 ORDER BY created_at DESC LIMIT 1`, issueID).Scan(&state, &skipReason)
		if state != handoffSkipped || skipReason != "open_decision" {
			t.Fatalf("handoff intent = (%q, %q), want (%q, %q)", state, skipReason, handoffSkipped, "open_decision")
		}
	})
}

func TestRoutingStatusWriteSkipsBlockedWithActiveWakeupLinksAndRearmsOnSweep(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	projectID, stepAgent, routingAgent := newRoutingWorkflowProject(t, "status-blocked")

	t.Run("missing blocker and wakeup routes normally", func(t *testing.T) {
		issueID := dbfx.Issue(t, "blocked-normal", testutil.Cols{
			"status": "in_progress", "project_id": projectID, "assignee_type": "agent", "assignee_id": stepAgent,
		})
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id=$1`, issueID) })

		updateIssueForTest(t, issueID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
		if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status IN ('queued','dispatched') AND force_fresh_session`, issueID, routingAgent); got != 1 {
			t.Fatalf("expected 1 fresh routing task without blocker/wakeup, got %d", got)
		}
	})

	t.Run("active wakeup skips status write, writes blocked_entry_link, and rearms when wakeup breaks", func(t *testing.T) {
		issueID := dbfx.Issue(t, "blocked-linked", testutil.Cols{
			"status": "in_progress", "project_id": projectID, "assignee_type": "agent", "assignee_id": stepAgent,
		})
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id=$1`, issueID) })
		targetID := dbfx.Issue(t, "blocked-target", testutil.Cols{"status": "in_progress"})

		var wakeupID string
		dbfx.QueryRow(t, `INSERT INTO issue_wakeup (id, workspace_id, issue_id, agent_id, created_by, instruction, kind, mode, condition, expires_at, on_timeout)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, 'continue', 'event', 'once', $5::jsonb, now() + interval '2 days', 'wake') RETURNING id::text`,
			testWorkspaceID, issueID, routingAgent, testUserID, `{"type":"other_issue","issue_id":"`+targetID+`","state":"done"}`).Scan(&wakeupID)

		updateIssueForTest(t, issueID, map[string]any{"status": "blocked", "blocked_on": "issue:" + targetID}).Want(http.StatusOK)
		if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1`, issueID); got != 0 {
			t.Fatalf("expected 0 task rows when linked wakeup exists, got %d", got)
		}
		var link string
		dbfx.QueryRow(t, `SELECT COALESCE(metadata->>'blocked_entry_link', '') FROM issue WHERE id=$1`, issueID).Scan(&link)
		if link != wakeupID {
			t.Fatalf("blocked_entry_link = %q, want %q", link, wakeupID)
		}
		var state, skipReason string
		dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE issue_id=$1 ORDER BY created_at DESC LIMIT 1`, issueID).Scan(&state, &skipReason)
		if state != handoffSkipped || skipReason != "blocked_entry_linked" {
			t.Fatalf("handoff intent = (%q, %q), want (%q, %q)", state, skipReason, handoffSkipped, "blocked_entry_linked")
		}

		// Healthy wakeup keeps 0 runs across sweeps; breaking the wakeup rearms once.
		if err := testHandler.SweepBlockedEntryLinks(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1`, issueID); got != 0 {
			t.Fatalf("live wakeup must not rearm, got %d task rows", got)
		}
		dbfx.Exec(t, `UPDATE issue_wakeup SET last_error='boom' WHERE id=$1`, wakeupID)
		if err := testHandler.SweepBlockedEntryLinks(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND force_fresh_session`, issueID, routingAgent); got != 1 {
			t.Fatalf("broken wakeup must rearm 1 fresh routing run, got %d", got)
		}
		dbfx.QueryRow(t, `SELECT COALESCE(metadata->>'blocked_entry_link', '') FROM issue WHERE id=$1`, issueID).Scan(&link)
		if link != "" {
			t.Fatalf("blocked_entry_link after rearm = %q, want empty", link)
		}
	})
}

func TestRoutingMergedEdgeClosesInBlockAndDispatchesInWarn(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	t.Run("block mode auto-closes to done with zero routing runs", func(t *testing.T) {
		c := newCloseOrDispatchEdgeEntry(t)
		configureWorkspaceRoutingAgentForTest(t, c.acceptor)
		c.seedVerdict(t, "review_passed", "[]", autoCloseHead, "1 hour")
		c.mergedPR(t, autoCloseHead, "main", "main")
		tickEdges(t)
		c.wantClosed(t)
		if runs := c.acceptorRuns(t); runs != 0 {
			t.Fatalf("routing runs in block mode = %d, want 0", runs)
		}
	})

	t.Run("warn mode stays merged and enqueues routing run without stranding", func(t *testing.T) {
		c := newCloseOrDispatchEdgeEntry(t)
		setAutoCloseMode(t, "warn")
		configureWorkspaceRoutingAgentForTest(t, c.acceptor)
		c.seedVerdict(t, "review_passed", "[]", autoCloseHead, "1 hour")
		c.mergedPR(t, autoCloseHead, "main", "main")
		tickEdges(t)
		if status, _, _ := issueStatusAndAssignee(t, c.issueID); status != "merged" {
			t.Fatalf("status in warn mode = %q, want merged", status)
		}
		if runs := c.acceptorRuns(t); runs != 1 {
			t.Fatalf("routing runs in warn mode = %d, want 1", runs)
		}
	})
}

func TestRoutingTaskClaimNeverAdoptsPriorSessionAndOmitsRepos(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	issueID, agentID := routingRunSkipIssue(t, "blocked")
	projectID := dbfx.Project(t, "routing claim")
	dbfx.Exec(t, `UPDATE issue SET project_id=$2 WHERE id=$1`, issueID, projectID)
	dbfx.Exec(t, `INSERT INTO project_resource (project_id, workspace_id, resource_type, resource_ref, position) VALUES ($1, $2, 'github_repo', $3::jsonb, 0)`, projectID, testWorkspaceID, `{"url":"https://github.com/example/routing-repo"}`)
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/example/workspace-repo"}})
	runtimeID := handlerTestRuntimeID(t)
	dbfx.Exec(t, `UPDATE agent SET runtime_id=$2 WHERE id=$1`, agentID, runtimeID)

	// Seed a warm completed coding session on the same (issue, agent, runtime)
	// to prove routing claims never adopt PriorSessionID or PriorWorkDir.
	dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id":    runtimeID,
		"issue_id":      issueID,
		"status":        "completed",
		"workflow_step": "in_progress",
		"session_id":    "ses-prior-coding-200k",
		"work_dir":      "/tmp/prior-coding-workdir",
		"started_at":    testutil.Raw("now() - interval '3 minutes'"),
		"completed_at":  testutil.Raw("now() - interval '1 minute'"),
	})
	dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "status": "queued"})

	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/claim", nil)
	req = withURLParam(req, "runtimeId", runtimeID)
	w := testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK)
	var response struct {
		Task *struct {
			PriorSessionID   string                `json:"prior_session_id"`
			PriorWorkDir     string                `json:"prior_work_dir"`
			Repos            []RepoData            `json:"repos"`
			ProjectResources []ProjectResourceData `json:"project_resources"`
			ProjectTitle     string                `json:"project_title"`
		} `json:"task"`
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Task == nil {
		t.Fatal("claim returned no task")
	}
	if response.Task.PriorSessionID != "" || response.Task.PriorWorkDir != "" {
		t.Fatalf("routing claim inherited prior coding session: session=%q workdir=%q", response.Task.PriorSessionID, response.Task.PriorWorkDir)
	}
	if len(response.Task.Repos) != 0 || len(response.Task.ProjectResources) != 0 {
		t.Fatalf("routing claim exposed checkout inputs: repos=%+v resources=%+v", response.Task.Repos, response.Task.ProjectResources)
	}
	if response.Task.ProjectTitle == "" {
		t.Fatal("routing claim omitted the compact project summary")
	}
}

func TestRoutingTaskForeignProjectDegradesWithoutFailingEnqueueOrClaim(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": localFallbackRepoURL, "description": "local"}})
	_, foreignProjectID := foreignWorkspaceWithProject(t, "foreign-routing-project-ws", "FRP")

	issueID, routingAgentID := routingRunSkipIssue(t, "blocked")
	dbfx.Exec(t, `UPDATE issue SET project_id=$2 WHERE id=$1`, issueID, foreignProjectID)
	runtimeID := handlerTestRuntimeID(t)
	dbfx.Exec(t, `UPDATE agent SET runtime_id=$2 WHERE id=$1`, routingAgentID, runtimeID)

	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	task, err := testHandler.TaskService.EnqueueTaskForIssueWithHandoff(ctx, issue, "route foreign project", pgtype.UUID{})
	if err != nil {
		t.Fatalf("enqueue routing task with foreign project_id: %v", err)
	}
	if !task.ForceFreshSession {
		t.Fatal("routing task with foreign project_id did not set force_fresh_session")
	}

	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/claim", nil)
	req = withURLParam(req, "runtimeId", runtimeID)
	w := testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK)
	assertNoForeignContext(t, w.Text(), foreignProjectID)

	var resp struct {
		Task *claimProjectFields `json:"task"`
	}
	w.JSON(&resp)
	if resp.Task == nil {
		t.Fatal("claim returned no task")
	}
	if len(resp.Task.Repos) != 0 || len(resp.Task.ProjectResources) != 0 {
		t.Fatalf("routing claim with foreign project_id exposed checkout inputs: repos=%+v resources=%+v", resp.Task.Repos, resp.Task.ProjectResources)
	}

	// Empty or non-object workspace settings JSON degrades to unconfigured rather
	// than wedging enqueue or claim.
	setWorkspaceSettings(t, `[]`)
	otherAgentID := createHandlerTestAgent(t, "non-routing foreign project agent", nil)
	dbfx.Exec(t, `UPDATE agent SET runtime_id=$2 WHERE id=$1`, otherAgentID, runtimeID)
	dbfx.Exec(t, `UPDATE issue SET assignee_type='agent', assignee_id=$2 WHERE id=$1`, issueID, otherAgentID)
	issue, err = testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testHandler.TaskService.EnqueueTaskForIssueWithHandoff(ctx, issue, "non-routing enqueue", pgtype.UUID{}); err != nil {
		t.Fatalf("enqueue with non-object workspace settings failed: %v", err)
	}
}
