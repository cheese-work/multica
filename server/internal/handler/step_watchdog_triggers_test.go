package handler

import (
	"context"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// Real-path tests for the step_watchdog recovery triggers: T1 (CompleteTask
// post-commit) and T2 (SweepIdleStartedIssues).

func (f stage2RecoveryFixture) activeTasks(t *testing.T) (n int) {
	t.Helper()
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued','dispatched','running')`, f.issueID).Scan(&n)
	return n
}

func (f stage2RecoveryFixture) activeTasksFor(t *testing.T, agentID string) (n int) {
	t.Helper()
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status IN ('queued','dispatched','running')`, f.issueID, agentID).Scan(&n)
	return n
}

// startRun inserts a running run by agentID on the fixture issue.
func (f stage2RecoveryFixture) startRun(t *testing.T, agentID string, startedAgoSecs int) string {
	t.Helper()
	return dbfx.Task(t, agentID, testutil.Cols{
		"issue_id":   f.issueID,
		"runtime_id": f.runtimeID,
		"status":     "running",
		"started_at": testutil.Raw("now() - make_interval(secs => " + strconv.Itoa(startedAgoSecs) + ")"),
	})
}

// completeRun drives the real daemon CompleteTask endpoint for taskID.
func completeRun(t *testing.T, taskID string) {
	t.Helper()
	w := httptest.NewRecorder()
	req := newOwnerDaemonRequest("POST", "/api/daemon/tasks/"+taskID+"/complete", map[string]any{"output": "Done."})
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("taskId", taskID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	testHandler.CompleteTask(w, req)
	if w.Code != 200 {
		t.Fatalf("CompleteTask: %d %s", w.Code, w.Body.String())
	}
}

func sweep(t *testing.T) {
	t.Helper()
	if err := testHandler.SweepIdleStartedIssues(context.Background()); err != nil {
		t.Logf("sweep returned (other workspaces may fail): %v", err)
	}
}

// settleSeedTasks marks every task on the issue terminal so the issue is
// quiescent apart from what the test adds next.
func (f stage2RecoveryFixture) settleTasks(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = COALESCE(completed_at, now()) WHERE issue_id = $1 AND status IN ('queued','dispatched','running')`, f.issueID)
}

// (1) A real CompleteTask with fresh timestamps enqueues exactly one recovery
// task in the same request; no aged fixture.
func TestStepWatchdogT1_CompletionEnqueuesOneRecoveryTask(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	run := f.startRun(t, f.authorID, 1)
	completeRun(t, run)

	rows := f.recoverRows(t)
	if len(rows) != 1 {
		t.Fatalf("recover rows = %d, want 1", len(rows))
	}
	if n := f.activeTasks(t); n != 1 {
		t.Fatalf("active tasks = %d, want 1 recovery task", n)
	}
}

// (2) T1 and T2 racing -> exactly one recover row and one task. (3) Replay and
// three more sweeps add nothing.
func TestStepWatchdogT1T2_RaceReplayAndSweepsStayAtOne(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	f.ageSignals(t, 15*time.Minute)
	run := f.startRun(t, f.authorID, 900)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status='completed', completed_at = now() - interval '15 minutes', created_at = now() - interval '15 minutes' WHERE id = $1`, run)

	task, err := testHandler.Queries.GetAgentTask(context.Background(), parseUUID(run))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); testHandler.maybeRecoverOnCompletion(context.Background(), &task) }()
	go func() { defer wg.Done(); _ = testHandler.SweepIdleStartedIssues(context.Background()) }()
	wg.Wait()

	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("recover rows after race = %d, want 1", n)
	}
	if n := f.activeTasks(t); n != 1 {
		t.Fatalf("active tasks after race = %d, want 1", n)
	}

	testHandler.maybeRecoverOnCompletion(context.Background(), &task)
	f.settleTasks(t)
	f.ageSignals(t, 15*time.Minute)
	for i := 0; i < 3; i++ {
		sweep(t)
	}
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("recover rows after replay and sweeps = %d, want 1", n)
	}
	if n := f.activeTasks(t); n != 0 {
		t.Fatalf("active tasks after replay and sweeps = %d, want 0 new tasks", n)
	}
}

// (4) A new status occurrence earns one more recovery.
func TestStepWatchdogT2_NewOccurrenceRecoversOnce(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	f.ageSignals(t, 15*time.Minute)
	sweep(t)
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("recover rows = %d, want 1", n)
	}
	f.settleTasks(t)
	f.addOrdinaryStatusChange(t, "in_progress", "agent_review", "ui_or_api")
	dbfx.Exec(t, `UPDATE issue SET assignee_id = $1 WHERE id = $2`, f.reviewer, f.issueID)
	f.ageSignals(t, 15*time.Minute)
	sweep(t)
	sweep(t)
	if n := len(f.recoverRows(t)); n != 2 {
		t.Fatalf("recover rows after new occurrence = %d, want 2", n)
	}
}

// (5a) Reconciliation itself queues the follow-up inside the real CompleteTask.
// T1 must run after it and see that task, so the issue ends with exactly that
// follow-up and no recovery row. Fails if T1 runs before reconciliation.
func TestStepWatchdogT1_ReconcileQueuedFollowUpIsNotDuplicated(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	run := f.startRun(t, f.authorID, 300)
	trigger := dbfx.Comment(t, f.issueID, "initial request", testutil.Cols{
		"created_at": testutil.Raw("now() - interval '10 minutes'"),
	})
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '10 minutes', trigger_comment_id = $2, delivered_comment_ids = ARRAY[$2::uuid] WHERE id = $1`, run, trigger)
	dbfx.Exec(t, `
		INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type, parent_id, created_at)
		VALUES ($1, $2, 'member', $3, 'also handle this', 'comment', $4, now() - interval '1 minute')
	`, f.issueID, testWorkspaceID, testUserID, trigger)

	completeRun(t, run)

	var fromTrigger int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued' AND trigger_comment_id IS NOT NULL`, f.issueID).Scan(&fromTrigger)
	if fromTrigger != 1 {
		t.Fatalf("queued comment-triggered follow-ups = %d, want exactly the reconcile follow-up", fromTrigger)
	}
	if n := f.activeTasks(t); n != 1 {
		t.Fatalf("active tasks = %d, want 1", n)
	}
	if rows := f.recoverRows(t); len(rows) != 0 {
		t.Fatalf("recover rows = %d, want 0 (follow-up already queued)", len(rows))
	}
}

// (5) Protected cases enqueue nothing.
func TestStepWatchdogT1_ProtectedCasesEnqueueNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f stage2RecoveryFixture) (runner string, startedAgoSecs int)
	}{
		{"consult run by a non-assignee", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			return f.reviewer, 1
		}},
		{"run started before the occurrence", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			f.addOrdinaryStatusChange(t, "todo", "in_progress", "ui_or_api")
			return f.authorID, 25 * 60
		}},
		{"reconcile follow-up queued", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			dbfx.Task(t, f.authorID, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "queued"})
			return f.authorID, 1
		}},
		{"live wakeup", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			dbfx.Insert(t, "issue_wakeup", testutil.Cols{
				"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": f.issueID,
				"agent_id": f.authorID, "created_by": testUserID, "instruction": "later",
				"kind": "at", "mode": "once", "next_fire_at": testutil.Raw("now() + interval '1 hour'"),
			})
			return f.authorID, 1
		}},
		{"open ask", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			dbfx.Insert(t, "decision_request", testutil.Cols{
				"workspace_id": testWorkspaceID, "issue_id": f.issueID, "asking_agent_id": f.authorID, "human_user_id": testUserID,
				"chat_session_id": uuid.NewString(), "escalation_class": "reversible", "origin": "asked", "status": "open",
			})
			return f.authorID, 1
		}},
		{"delivery_stop", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			dbfx.Exec(t, `UPDATE issue SET metadata = '{"delivery_stop":"stopped"}'::jsonb WHERE id = $1`, f.issueID)
			return f.authorID, 1
		}},
		{"paused project", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			dbfx.Exec(t, `UPDATE project SET status = 'paused' WHERE id = $1`, f.projectID)
			return f.authorID, 1
		}},
		{"mode shadow", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			setWatchdogMode(t, "shadow")
			return f.authorID, 1
		}},
		{"mode off", func(t *testing.T, f stage2RecoveryFixture) (string, int) {
			setWatchdogMode(t, "off")
			return f.authorID, 1
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupStage2RecoveryFixture(t, true)
			runner, startedAgo := tc.setup(t, f)
			before := f.activeTasks(t)
			run := f.startRun(t, runner, startedAgo)
			completeRun(t, run)
			if n := len(f.recoverRows(t)); n != 0 {
				t.Fatalf("recover rows = %d, want 0", n)
			}
			if n := f.activeTasks(t); n != before {
				t.Fatalf("active tasks = %d, want %d (no new task)", n, before)
			}
		})
	}
}

// (6) T2 with idle_since younger than the threshold does nothing.
func TestStepWatchdogT2_YoungerThanThresholdEnqueuesNothing(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	f.ageSignals(t, 2*time.Minute) // threshold is 5 min in the fixture
	sweep(t)
	if n := len(f.recoverRows(t)); n != 0 {
		t.Fatalf("recover rows = %d, want 0", n)
	}
	if n := f.activeTasks(t); n != 0 {
		t.Fatalf("active tasks = %d, want 0", n)
	}
}

// (7) Safety control, not a recovery promise: a scheduling-paused or archived
// assignee receives no task, leaves at most one recover row, and any hold has
// a reason. Further sweeps add nothing.
func TestStepWatchdogT2_PausedOrArchivedAssigneeSafetyControl(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"paused", `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`},
		{"archived", `UPDATE agent SET archived_at = now() WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupStage2RecoveryFixture(t, true)
			f.ageSignals(t, 15*time.Minute)
			dbfx.Exec(t, tc.sql, f.authorID)
			sweep(t)
			first := len(f.recoverRows(t))
			if first > 1 {
				t.Fatalf("recover rows = %d, want at most 1", first)
			}
			if n := f.activeTasksFor(t, f.authorID); n != 0 {
				t.Fatalf("tasks for %s agent = %d, want 0", tc.name, n)
			}
			for _, r := range f.recoverRows(t) {
				if r.Outcome == recoveryOutcomeHeld && decodeRecoveryDetails(t, r.Details).Reason == "" {
					t.Fatalf("hold without reason: %s", string(r.Details))
				}
			}
			total := taskCount(t, f.issueID)
			for i := 0; i < 5; i++ {
				f.ageSignals(t, 15*time.Minute)
				sweep(t)
			}
			if n := len(f.recoverRows(t)); n != first {
				t.Fatalf("recover rows after 5 sweeps = %d, want %d", n, first)
			}
			if n := taskCount(t, f.issueID); n != total {
				t.Fatalf("task rows after 5 sweeps = %d, want %d", n, total)
			}
		})
	}
}

// (8) Status boundary: the same issue at todo is untouched, as today.
func TestStepWatchdog_StatusBoundaryTodoUnchanged(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	wf := createTestWorkflowSteps(t, "S2-Todo-"+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "author"}},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "done"},
	})
	setProjectWorkflow(t, f.projectID, map[string]any{"workflow_id": wf.ID})
	dbfx.Exec(t, `UPDATE issue SET status = 'todo' WHERE id = $1`, f.issueID)
	f.ageSignals(t, 15*time.Minute)
	sweep(t)
	run := f.startRun(t, f.authorID, 1)
	completeRun(t, run)
	if n := len(f.recoverRows(t)); n != 0 {
		t.Fatalf("recover rows at todo = %d, want 0", n)
	}
	if n := f.activeTasks(t); n != 0 {
		t.Fatalf("active tasks at todo = %d, want 0", n)
	}
}
