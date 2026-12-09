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

func routingRunSkipIssue(t *testing.T, status string) (string, string) {
	t.Helper()
	issueID := dbfx.Issue(t, "routing-skip", testutil.Cols{"status": status})
	agentID := createHandlerTestAgent(t, "routing skip agent", nil)
	dbfx.Exec(t, `UPDATE issue SET assignee_type='agent', assignee_id=$2 WHERE id=$1`, issueID, agentID)
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{background_agents}', jsonb_build_object('routing', jsonb_build_object('agent_id', $2::text))) WHERE id=$1`, testWorkspaceID, agentID)
	return issueID, agentID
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
		t.Fatal("routing task did not set force_fresh_session")
	}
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

func TestRedundantRoutingRunReasonSkipsCleanAutoClosedMergedIssue(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newAutoCloseMerged(t, "block")
	c.mergedPR(t, autoCloseHead, "main", "main")
	dbfx.Exec(t, `UPDATE issue SET status='merged', assignee_type='agent', assignee_id=$2 WHERE id=$1`, c.issueID, c.acceptor)
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{background_agents}', jsonb_build_object('routing', jsonb_build_object('agent_id', $2::text))) WHERE id=$1`, testWorkspaceID, c.acceptor)
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(c.issueID))
	if err != nil {
		t.Fatal(err)
	}
	if reason, err := testHandler.redundantRoutingRunReason(context.Background(), testHandler.Queries, issue); err != nil || reason != "auto_close_ready" {
		t.Fatalf("clean merged issue: reason=%q err=%v", reason, err)
	}
}

func TestRoutingTaskClaimOmitsProjectAndWorkspaceRepos(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	issueID, agentID := routingRunSkipIssue(t, "blocked")
	projectID := dbfx.Project(t, "routing claim")
	dbfx.Exec(t, `UPDATE issue SET project_id=$2 WHERE id=$1`, issueID, projectID)
	dbfx.Exec(t, `INSERT INTO project_resource (project_id, workspace_id, resource_type, resource_ref, position) VALUES ($1, $2, 'github_repo', $3::jsonb, 0)`, projectID, testWorkspaceID, `{"url":"https://github.com/example/routing-repo"}`)
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/example/workspace-repo"}})
	runtimeID := handlerTestRuntimeID(t)
	dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID})
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/claim", nil)
	req = withURLParam(req, "runtimeId", runtimeID)
	w := testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK)
	var response struct {
		Task *struct {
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
	if len(response.Task.Repos) != 0 || len(response.Task.ProjectResources) != 0 {
		t.Fatalf("routing claim exposed checkout inputs: repos=%+v resources=%+v", response.Task.Repos, response.Task.ProjectResources)
	}
	if response.Task.ProjectTitle == "" {
		t.Fatal("routing claim omitted the compact project summary")
	}
}
