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

// CHE-11108: transitioning out of todo/in_progress into agent_review, in_review,
// approved, done, or cancelled must disable non-observe author wakeups created
// during the outgoing step when they target an agent other than the new
// assignee and carry no cross-step condition (until_status / until_issue / PR
// conflicts or merged watch).
func TestRetireOutgoingStepAuthorWakeupsOnWorkflowTransition(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	svc := service.IssueWakeupService{Tasks: testHandler.TaskService}
	authorID := dbfx.Agent(t, "step retire author", testRuntimeID)
	reviewerID := dbfx.Agent(t, "step retire reviewer", testRuntimeID)
	createTestCustomStatus(t, "agent_review", "started")
	createTestCustomStatus(t, "approved", "started")

	for _, tc := range []struct {
		name         string
		fromStatus   string
		toStatus     string
		newAssignee  string // empty means member/unassigned
		closedTarget bool
	}{
		{"in_progress_to_agent_review", "in_progress", "agent_review", reviewerID, false},
		{"in_progress_to_in_review", "in_progress", "in_review", "", false},
		{"todo_to_approved", "todo", "approved", reviewerID, false},
		{"in_progress_to_done", "in_progress", "done", "", true},
		{"todo_to_cancelled", "todo", "cancelled", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issueID := dbfx.Issue(t, "retire "+tc.name, testutil.Cols{
				"status": tc.fromStatus, "assignee_type": "agent", "assignee_id": authorID,
			})
			otherIssueID := dbfx.Issue(t, "retire watched "+tc.name)
			dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issueID)
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issueID)

			sourceTask := dbfx.Task(t, authorID, testutil.Cols{
				"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running", "workflow_step": tc.fromStatus,
			})
			sourceUUID := parseUUID(sourceTask)
			issueUUID := parseUUID(issueID)
			userUUID := parseUUID(testUserID)

			mustCreate := func(src pgtype.UUID, in service.WakeupInput) string {
				t.Helper()
				w, err := svc.Create(ctx, issueUUID, userUUID, src, in)
				if err != nil {
					t.Fatalf("create wakeup (%+v): %v", in, err)
				}
				return uuidToString(w.ID)
			}

			// 1. Outgoing step fallback poll wakeup -> MUST be retired.
			pollID := mustCreate(sourceUUID, service.WakeupInput{
				AgentID: authorID, Kind: "at", AfterSeconds: 600, Instruction: "poll PR checks",
			})
			// Queue an unstarted task for pollID to verify it is cancelled.
			pollTask := dbfx.Task(t, authorID, testutil.Cols{
				"issue_id": issueID, "runtime_id": testRuntimeID, "status": "queued",
				"context": `{"wakeup_id":"` + pollID + `"}`,
			})
			// 2. Outgoing step PR checks_finished wakeup -> MUST be retired.
			checksID := mustCreate(sourceUUID, service.WakeupInput{
				AgentID: authorID, Kind: "event", Instruction: "react to checks",
				Condition: json.RawMessage(`{"type":"pull_request","event":"checks_finished"}`),
			})
			// 3. Observe wakeup -> MUST be preserved (on non-closed targets).
			observeID := mustCreate(sourceUUID, service.WakeupInput{
				AgentID: authorID, Kind: "event", EventTypes: []string{"comment.created"},
				Purpose: "observe", Instruction: "observe comments",
			})
			// 4. Cross-step until_status wakeup -> MUST be preserved (on non-closed targets).
			untilStatusID := mustCreate(sourceUUID, service.WakeupInput{
				AgentID: authorID, Kind: "event", Instruction: "wake on rework",
				Condition: json.RawMessage(`{"type":"issue_field","field":"status","value":"in_progress"}`),
			})
			// 5. Cross-step until_issue wakeup -> MUST be preserved (on non-closed targets).
			untilIssueID := mustCreate(sourceUUID, service.WakeupInput{
				AgentID: authorID, Kind: "event", Instruction: "wake when other done",
				Condition: json.RawMessage(`{"type":"other_issue","issue_id":"` + otherIssueID + `","state":"done"}`),
			})
			// 6. Cross-step PR conflicts watch -> MUST be preserved (on non-closed targets).
			conflictsID := mustCreate(sourceUUID, service.WakeupInput{
				AgentID: authorID, Kind: "event", Instruction: "resolve PR conflicts",
				Condition: json.RawMessage(`{"type":"pull_request","event":"conflicts"}`),
			})
			// 7. Wakeup targeting the new assignee -> MUST be preserved when newAssignee is set.
			var targetNewID string
			if tc.newAssignee != "" {
				targetNewID = mustCreate(sourceUUID, service.WakeupInput{
					AgentID: tc.newAssignee, Kind: "at", AfterSeconds: 600, Instruction: "reviewer check",
				})
			}

			payload := map[string]any{"status": tc.toStatus}
			if tc.newAssignee != "" {
				payload["assignee_type"] = "agent"
				payload["assignee_id"] = tc.newAssignee
			} else {
				payload["assignee_type"] = "member"
				payload["assignee_id"] = testUserID
			}
			req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issueID, payload), "id", issueID)
			testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

			readWakeup := func(id string) (enabled bool, disabled bool, lastErr string) {
				t.Helper()
				var d pgtype.Timestamptz
				var e pgtype.Text
				if err := testPool.QueryRow(ctx, `SELECT enabled, disabled_at, last_error FROM issue_wakeup WHERE id=$1`, id).Scan(&enabled, &d, &e); err != nil {
					t.Fatalf("read wakeup %s: %v", id, err)
				}
				return enabled, d.Valid, e.String
			}

			// Outgoing author step wakeups must be disabled with retired_on_step_change.
			for name, id := range map[string]string{"poll": pollID, "checks": checksID} {
				enabled, disabled, lastErr := readWakeup(id)
				if enabled || !disabled || lastErr != "retired_on_step_change" {
					t.Errorf("%s wakeup = enabled:%v disabled:%v last_error:%q; want disabled with retired_on_step_change", name, enabled, disabled, lastErr)
				}
			}

			// Unstarted task for retired poll wakeup must be cancelled.
			var taskStatus, taskErr string
			dbfx.QueryRow(t, `SELECT status, COALESCE(error, '') FROM agent_task_queue WHERE id=$1`, pollTask).Scan(&taskStatus, &taskErr)
			if taskStatus != "cancelled" {
				t.Errorf("retired wakeup queued task = %s (%q), want cancelled", taskStatus, taskErr)
			}

			if !tc.closedTarget {
				preserved := map[string]string{
					"observe":      observeID,
					"until_status": untilStatusID,
					"until_issue":  untilIssueID,
					"conflicts":    conflictsID,
				}
				if targetNewID != "" {
					preserved["new_assignee"] = targetNewID
				}
				for name, id := range preserved {
					enabled, disabled, lastErr := readWakeup(id)
					if !enabled || disabled {
						t.Errorf("%s wakeup was unexpectedly retired: enabled:%v disabled:%v last_error:%q", name, enabled, disabled, lastErr)
					}
				}
			}
		})
	}
}

// CHE-11108: moving todo -> in_progress stays in the author phase and must NOT
// retire author wakeups.
func TestTodoToInProgressDoesNotRetireAuthorWakeups(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	svc := service.IssueWakeupService{Tasks: testHandler.TaskService}
	authorID := dbfx.Agent(t, "todo to in_progress author", testRuntimeID)
	otherAgentID := dbfx.Agent(t, "todo to in_progress other", testRuntimeID)
	issueID := dbfx.Issue(t, "stay author phase", testutil.Cols{
		"status": "todo", "assignee_type": "agent", "assignee_id": authorID,
	})
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issueID)
	sourceTask := dbfx.Task(t, authorID, testutil.Cols{
		"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running", "workflow_step": "todo",
	})

	w, err := svc.Create(ctx, parseUUID(issueID), parseUUID(testUserID), parseUUID(sourceTask), service.WakeupInput{
		AgentID: authorID, Kind: "at", AfterSeconds: 600, Instruction: "author check",
	})
	if err != nil {
		t.Fatal(err)
	}

	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issueID, map[string]any{
		"status": "in_progress", "assignee_type": "agent", "assignee_id": otherAgentID,
	}), "id", issueID)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

	var enabled bool
	dbfx.QueryRow(t, `SELECT enabled FROM issue_wakeup WHERE id=$1`, w.ID).Scan(&enabled)
	if !enabled {
		t.Fatal("todo -> in_progress unexpectedly retired author wakeup")
	}
}
