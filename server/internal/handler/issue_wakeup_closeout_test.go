package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func fireTestWakeup(t *testing.T, svc *service.IssueWakeupService, w db.IssueWakeup) db.AgentTaskQueue {
	t.Helper()
	ctx := context.Background()
	dbfx.Exec(t, `UPDATE issue_wakeup SET next_fire_at = now() - interval '1 second' WHERE id = $1`, w.ID)
	if err := svc.DispatchRule(ctx, w.WorkspaceID, w.ID); err != nil {
		t.Fatalf("DispatchRule: %v", err)
	}
	updated, err := testHandler.Queries.GetIssueWakeup(ctx, db.GetIssueWakeupParams{ID: w.ID, WorkspaceID: w.WorkspaceID})
	if err != nil {
		t.Fatalf("GetIssueWakeup: %v", err)
	}
	task, err := testHandler.Queries.GetAgentTask(ctx, updated.LastTaskID)
	if err != nil {
		t.Fatalf("wakeup did not queue task: %v", err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, task.ID)
	task, err = testHandler.Queries.GetAgentTask(ctx, updated.LastTaskID)
	if err != nil {
		t.Fatalf("reload wakeup task: %v", err)
	}
	return task
}

// A post-merge closeout run registers a condition/time wakeup while the issue is
// at merged, then parks the issue in blocked in that same turn. When the wakeup
// fires and all closeout predicates hold (merged PR on default branch, 0 open
// PRs, all children terminal, 0 open decisions), the wakeup run receives
// actionable status instructions and transitions blocked -> done cleanly without
// a human rerun when merged and blocked share one handler and the edge exists.
// A separate handler and restricted edges remain in force.
func TestPostMergeWakeupCloseoutTransitionsBlockedToDone(t *testing.T) {
	for _, tc := range []struct {
		name               string
		separateBlockedOwn bool
		viaRouteEndpoint   bool
		omitBlockedDone    bool
	}{
		{
			name: "same handler via status update",
		},
		{
			name:             "same handler via route endpoint",
			viaRouteEndpoint: true,
		},
		{
			name:               "separate blocked handler and restricted blocked edges",
			separateBlockedOwn: true,
			omitBlockedDone:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newAutoCloseMerged(t, "off")
			ctx := context.Background()
			svc := &service.IssueWakeupService{Tasks: testHandler.TaskService}

			blockedHandler := c.acceptor
			if tc.separateBlockedOwn {
				blockedHandler = createHandlerTestAgent(t, "blocked-triage-agent", nil)
			}
			steps := []map[string]any{
				{"status_key": "in_progress"},
				{"status_key": "agent_review", "edges": []map[string]any{
					{"to": "in_progress", "guard": "agent_verdict(CHANGES)"},
					{"to": "in_review", "guard": "agent_verdict(PASS)"},
				}},
				{"status_key": "in_review", "edges": []map[string]any{{"to": "merged", "guard": "agent_done"}}},
				{"status_key": "merged", "edges": []map[string]any{
					{"to": "done", "guard": "agent_done"},
					{"to": "blocked", "guard": "agent_done"},
				}},
				{"status_key": "blocked", "edges": func() []map[string]any {
					if tc.omitBlockedDone {
						return []map[string]any{{"to": "in_progress", "guard": "agent_done"}}
					}
					return []map[string]any{
						{"to": "in_progress", "guard": "agent_done"},
						{"to": "done", "guard": "agent_done"},
					}
				}()},
				{"status_key": "done"},
			}
			wf := createTestWorkflowSteps(t, "Wakeup closeout "+workflowTestSuffix(), steps)
			setProjectWorkflow(t, c.projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
			setColumnHandoff(t, c.projectID, "merged", handToAgent(c.acceptor, "Verify post-merge checks, then close.")).Want(http.StatusOK)
			setColumnHandoff(t, c.projectID, "blocked", handToAgent(blockedHandler, "Unblock or close when post-merge checks pass.")).Want(http.StatusOK)

			// Seed merged PR on default branch and a completed child issue.
			c.mergedPR(t, autoCloseHead, "main", "main")
			childID := dbfx.Issue(t, "terminal child", testutil.Cols{
				"project_id": c.projectID, "parent_issue_id": c.issueID, "status": "done",
			})
			_ = childID

			c.enterMerged(t)
			var closeoutTaskID string
			dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`,
				c.issueID, c.acceptor).Scan(&closeoutTaskID)
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, closeoutTaskID)

			// Register post-merge check wakeup first (while issue is still at merged),
			// then move merged -> blocked in the same run.
			dbfx.Cleanup(t, `DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id = $1)`, c.issueID)
			dbfx.Cleanup(t, `DELETE FROM issue_wakeup WHERE issue_id = $1`, c.issueID)
			w, err := svc.Create(ctx, util.MustParseUUID(c.issueID), util.MustParseUUID(testUserID), util.MustParseUUID(closeoutTaskID),
				service.WakeupInput{AgentID: c.acceptor, Kind: "at", AfterSeconds: 60, Instruction: "Verify post-merge sync and complete closeout"})
			if err != nil {
				t.Fatalf("create wakeup: %v", err)
			}

			if tc.viaRouteEndpoint {
				conf := 0.95
				req := withURLParam(newRequest(http.MethodPost, "/api/issues/"+c.issueID+"/route", map[string]any{
					"status": "blocked", "reason": "waiting on post-merge sync", "confidence": conf,
				}), "id", c.issueID)
				req.Header.Set("X-Actor-Source", "task_token")
				req.Header.Set("X-Agent-ID", c.acceptor)
				req.Header.Set("X-Task-ID", closeoutTaskID)
				testutil.Call(t, testHandler.RouteIssue, req).Want(http.StatusOK)
			} else {
				agentUpdateIssue(t, c.issueID, c.acceptor, closeoutTaskID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
			}
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE issue_id = $1 AND status IN ('queued', 'running')`, c.issueID)

			wakeupTask := fireTestWakeup(t, svc, w)
			if wakeupTask.WorkflowStep.String != "blocked" {
				t.Fatalf("wakeup task workflow_step = %q, want blocked", wakeupTask.WorkflowStep.String)
			}

			issueRow, err := testHandler.Queries.GetIssue(ctx, util.MustParseUUID(c.issueID))
			if err != nil {
				t.Fatalf("GetIssue: %v", err)
			}
			for _, legacy := range []bool{false, true} {
				claim := testHandler.claimProjectWorkflow(ctx, issueRow, &wakeupTask, legacy, legacy)
				if claim == nil {
					t.Fatalf("legacy=%v: nil claimProjectWorkflow", legacy)
				}
				if tc.separateBlockedOwn {
					if !strings.Contains(claim.Brief, "You are not its assignee: leave the status to them") {
						t.Fatalf("legacy=%v: expected observer brief:\n%s", legacy, claim.Brief)
					}
					continue
				}
				for _, forbidden := range []string{
					"Do not change the issue's status in this run",
					"remains bound to",
					"You are not its assignee: leave the status to them",
				} {
					if strings.Contains(claim.Brief, forbidden) {
						t.Fatalf("legacy=%v: wakeup brief forbade closeout (%q):\n%s", legacy, forbidden, claim.Brief)
					}
				}
			}

			if tc.omitBlockedDone {
				body := agentUpdateIssue(t, c.issueID, c.acceptor, util.UUIDToString(wakeupTask.ID), map[string]any{"status": "done"}).Want(http.StatusBadRequest).Map()
				if body["code"] != "status_move_not_allowed" {
					t.Fatalf("expected status_move_not_allowed, got %v", body)
				}
				if gotStatus, _, _ := issueStatusAndAssignee(t, c.issueID); gotStatus != "blocked" {
					t.Fatalf("issue status = %q, want blocked", gotStatus)
				}
				return
			}
			agentUpdateIssue(t, c.issueID, c.acceptor, util.UUIDToString(wakeupTask.ID), map[string]any{"status": "done"}).Want(http.StatusOK)
			if gotStatus, _, _ := issueStatusAndAssignee(t, c.issueID); gotStatus != "done" {
				t.Fatalf("issue status after wakeup closeout = %q, want done", gotStatus)
			}
		})
	}
}

// Safety controls: external moves to blocked still trigger workflow_step_moved;
// non-blocked handoffs (in_progress -> agent_review) do not carry author wakeups
// onto the reviewer's step; and blocked -> done on a restricted workflow still
// refuses when closeout predicates (e.g. an open child issue) are unmet.
func TestPostMergeWakeupCloseoutPreservesSafetyGuards(t *testing.T) {
	ctx := context.Background()
	svc := &service.IssueWakeupService{Tasks: testHandler.TaskService}

	t.Run("external move to blocked still refuses with workflow_step_moved", func(t *testing.T) {
		c := newAutoCloseMerged(t, "off")
		c.mergedPR(t, autoCloseHead, "main", "main")
		c.enterMerged(t)

		var closeoutTaskID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`,
			c.issueID, c.acceptor).Scan(&closeoutTaskID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, closeoutTaskID)

		dbfx.Cleanup(t, `DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id = $1)`, c.issueID)
		dbfx.Cleanup(t, `DELETE FROM issue_wakeup WHERE issue_id = $1`, c.issueID)
		w, err := svc.Create(ctx, util.MustParseUUID(c.issueID), util.MustParseUUID(testUserID), util.MustParseUUID(closeoutTaskID),
			service.WakeupInput{AgentID: c.acceptor, Kind: "at", AfterSeconds: 60, Instruction: "recheck"})
		if err != nil {
			t.Fatalf("create wakeup: %v", err)
		}

		// Someone else (a member, not closeoutTaskID) moves the issue to blocked.
		updateIssueForTest(t, c.issueID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
		wakeupTask := fireTestWakeup(t, svc, w)

		body := agentUpdateIssue(t, c.issueID, c.acceptor, util.UUIDToString(wakeupTask.ID), map[string]any{"status": "done"}).Want(http.StatusConflict).Map()
		if body["code"] != "workflow_step_moved" {
			t.Fatalf("expected workflow_step_moved on external move, got %v", body)
		}
	})

	t.Run("non-blocked handoff keeps earlier wakeup bound to its registering step", func(t *testing.T) {
		c := newAutoCloseMerged(t, "off")
		triageAgent := createHandlerTestAgent(t, "triage-agent", nil)
		author := createHandlerTestAgent(t, "author-agent", nil)
		setColumnHandoff(t, c.projectID, "todo", handToAgent(triageAgent, "Scope it.")).Want(http.StatusOK)
		setColumnHandoff(t, c.projectID, "in_progress", handToAgent(author, "Implement.")).Want(http.StatusOK)
		updateIssueForTest(t, c.issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)

		var triageTaskID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`,
			c.issueID, triageAgent).Scan(&triageTaskID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, triageTaskID)

		dbfx.Cleanup(t, `DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id = $1)`, c.issueID)
		dbfx.Cleanup(t, `DELETE FROM issue_wakeup WHERE issue_id = $1`, c.issueID)
		w, err := svc.Create(ctx, util.MustParseUUID(c.issueID), util.MustParseUUID(testUserID), util.MustParseUUID(triageTaskID),
			service.WakeupInput{AgentID: triageAgent, Kind: "at", AfterSeconds: 60, Instruction: "recheck scope"})
		if err != nil {
			t.Fatalf("create wakeup: %v", err)
		}

		agentUpdateIssue(t, c.issueID, triageAgent, triageTaskID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE issue_id = $1 AND status IN ('queued', 'running')`, c.issueID)
		wakeupTask := fireTestWakeup(t, svc, w)

		body := agentUpdateIssue(t, c.issueID, triageAgent, util.UUIDToString(wakeupTask.ID), map[string]any{"status": "blocked"}).Want(http.StatusConflict).Map()
		if body["code"] != "workflow_step_moved" {
			t.Fatalf("expected workflow_step_moved when todo wakeup fires during in_progress, got %v", body)
		}
	})

	t.Run("restricted blocked step still refuses done when open child remains", func(t *testing.T) {
		c := newAutoCloseMerged(t, "off")
		steps := []map[string]any{
			{"status_key": "in_progress"},
			{"status_key": "in_review", "edges": []map[string]any{{"to": "merged", "guard": "agent_done"}}},
			{"status_key": "merged", "edges": []map[string]any{{"to": "blocked", "guard": "agent_done"}}},
			{"status_key": "blocked", "edges": []map[string]any{{"to": "in_progress", "guard": "agent_done"}}},
			{"status_key": "done"},
		}
		wf := createTestWorkflowSteps(t, "Restricted blocked "+workflowTestSuffix(), steps)
		setProjectWorkflow(t, c.projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
		setColumnHandoff(t, c.projectID, "merged", handToAgent(c.acceptor, "Close it.")).Want(http.StatusOK)
		setColumnHandoff(t, c.projectID, "blocked", handToAgent(c.acceptor, "Unblock it.")).Want(http.StatusOK)

		c.mergedPR(t, autoCloseHead, "main", "main")
		_ = dbfx.Issue(t, "open child", testutil.Cols{
			"project_id": c.projectID, "parent_issue_id": c.issueID, "status": "in_progress",
		})

		c.enterMerged(t)
		var closeoutTaskID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`,
			c.issueID, c.acceptor).Scan(&closeoutTaskID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, closeoutTaskID)

		dbfx.Cleanup(t, `DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id = $1)`, c.issueID)
		dbfx.Cleanup(t, `DELETE FROM issue_wakeup WHERE issue_id = $1`, c.issueID)
		w, err := svc.Create(ctx, util.MustParseUUID(c.issueID), util.MustParseUUID(testUserID), util.MustParseUUID(closeoutTaskID),
			service.WakeupInput{AgentID: c.acceptor, Kind: "at", AfterSeconds: 60, Instruction: "verify child"})
		if err != nil {
			t.Fatalf("create wakeup: %v", err)
		}
		agentUpdateIssue(t, c.issueID, c.acceptor, closeoutTaskID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE issue_id = $1 AND status IN ('queued', 'running')`, c.issueID)
		wakeupTask := fireTestWakeup(t, svc, w)

		body := agentUpdateIssue(t, c.issueID, c.acceptor, util.UUIDToString(wakeupTask.ID), map[string]any{"status": "done"}).Want(http.StatusBadRequest).Map()
		if body["code"] != "status_move_not_allowed" {
			t.Fatalf("expected status_move_not_allowed with open child, got %v", body)
		}
	})

	t.Run("observer wakeup stays bound to merged when registering run parks in blocked", func(t *testing.T) {
		c := newAutoCloseMerged(t, "off")
		steps := []map[string]any{
			{"status_key": "in_progress"},
			{"status_key": "in_review", "edges": []map[string]any{{"to": "merged", "guard": "agent_done"}}},
			{"status_key": "merged", "edges": []map[string]any{{"to": "blocked", "guard": "agent_done"}}},
			{"status_key": "blocked", "edges": []map[string]any{{"to": "in_progress", "guard": "agent_done"}}},
			{"status_key": "done"},
		}
		wf := createTestWorkflowSteps(t, "Observer blocked "+workflowTestSuffix(), steps)
		setProjectWorkflow(t, c.projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)
		setColumnHandoff(t, c.projectID, "merged", handToAgent(c.acceptor, "Close it.")).Want(http.StatusOK)
		setColumnHandoff(t, c.projectID, "blocked", handToAgent(c.acceptor, "Unblock it.")).Want(http.StatusOK)
		c.mergedPR(t, autoCloseHead, "main", "main")
		c.enterMerged(t)

		var closeoutTaskID string
		dbfx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`,
			c.issueID, c.acceptor).Scan(&closeoutTaskID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1`, closeoutTaskID)

		dbfx.Cleanup(t, `DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id = $1)`, c.issueID)
		dbfx.Cleanup(t, `DELETE FROM issue_wakeup WHERE issue_id = $1`, c.issueID)
		w, err := svc.Create(ctx, util.MustParseUUID(c.issueID), util.MustParseUUID(testUserID), util.MustParseUUID(closeoutTaskID),
			service.WakeupInput{AgentID: c.acceptor, Kind: "event", EventTypes: []string{"comment.created"}, Purpose: "observe", Instruction: "passive observe"})
		if err != nil {
			t.Fatalf("create wakeup: %v", err)
		}
		agentUpdateIssue(t, c.issueID, c.acceptor, closeoutTaskID, map[string]any{"status": "blocked"}).Want(http.StatusOK)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE issue_id = $1 AND status IN ('queued', 'running')`, c.issueID)
		dbfx.Comment(t, c.issueID, "observer ping")
		wakeupTask := fireTestWakeup(t, svc, w)
		if wakeupTask.WorkflowStep.String != "merged" {
			t.Fatalf("observer wakeup workflow_step = %q, want merged", wakeupTask.WorkflowStep.String)
		}
	})
}
