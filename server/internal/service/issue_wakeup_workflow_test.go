package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Project workflows × wakeups (MUL-7420).

// A wakeup continues the run that registered it, so its run keeps that run's
// workflow step: when someone else moved the issue in between, the wakeup's
// status changes are refused like the registering run's would be. A wakeup a
// member registered has no such run and starts from the issue's status.
func TestWakeupRunKeepsTheRegisteringRunsStep(t *testing.T) {
	t.Run("issue following its project", func(t *testing.T) { wakeupRunKeepsStep(t, false) })
	t.Run("issue with a workflow override", func(t *testing.T) { wakeupRunKeepsStep(t, true) })
}

func wakeupRunKeepsStep(t *testing.T, overridden bool) {
	f, s, issue, agent := wakeFixture(t)
	ctx := context.Background()
	if overridden {
		var workflowID string
		f.QueryRow(t, `INSERT INTO issue_workflow (workspace_id, name, description, initial_status_key, steps)
			VALUES ($1, 'Wakeup override '||gen_random_uuid()::text, '', 'todo', '[]'::jsonb) RETURNING id::text`, f.WorkspaceID).Scan(&workflowID)
		f.Cleanup(t, "DELETE FROM issue_workflow WHERE id=$1", workflowID)
		f.Exec(t, "UPDATE issue SET workflow_id=$2 WHERE id=$1", issue, workflowID)
	}
	// The registering run is current: the issue is still at its step.
	f.Exec(t, "UPDATE issue SET status='in_progress' WHERE id=$1", issue)
	source := f.Task(t, agent, testutil.Cols{
		"issue_id": issue, "status": "completed", "workflow_step": "in_progress",
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
	})
	fire := func(w db.IssueWakeup) db.AgentTaskQueue {
		t.Helper()
		f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id=$1", w.ID)
		wakeDispatch(t, s, w)
		got, _ := f.q.GetIssueWakeup(ctx, db.GetIssueWakeupParams{ID: w.ID, WorkspaceID: w.WorkspaceID})
		task, err := f.q.GetAgentTask(ctx, got.LastTaskID)
		if err != nil {
			t.Fatalf("wakeup did not queue a run: %v", err)
		}
		var recordedStep string
		f.QueryRow(t, `SELECT details->>'status' FROM activity_log WHERE issue_id=$1 AND action='workflow_role' AND details->>'task_id'=$2`, issue, util.UUIDToString(task.ID)).Scan(&recordedStep)
		if recordedStep != task.WorkflowStep.String {
			t.Fatalf("wakeup role recorded step %q, want %q", recordedStep, task.WorkflowStep.String)
		}
		return task
	}

	fromRun, err := s.Create(ctx, issue, parseTestUUID(t, f.UserID), parseTestUUID(t, source),
		WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 1, Instruction: "check CI, then hand to review"})
	if err != nil {
		t.Fatal(err)
	}
	fromMember := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 1, Instruction: "daily check"})
	// Someone else parks the issue before either fires.
	f.Exec(t, "UPDATE issue SET status='blocked' WHERE id=$1", issue)

	if got := fire(fromRun).WorkflowStep; got.String != "in_progress" {
		t.Fatalf("wakeup from a run works on %q, want the run's in_progress", got.String)
	}
	f.Exec(t, "UPDATE agent_task_queue SET status='cancelled',completed_at=now() WHERE issue_id=$1 AND status='queued'", issue)
	if got := fire(fromMember).WorkflowStep; got.String != "blocked" {
		t.Fatalf("wakeup from a member works on %q, want the issue's blocked", got.String)
	}
}

// A run that registers a wakeup after someone else moved the issue decides
// from where the issue is now, so its wakeup works on that status, not on the
// run's stale step: inheriting the stale step would refuse every status change
// of the wakeup's run and of every wakeup that run registers in turn (CHE-2298).
func TestWakeupFromStaleRunWorksOnTheIssuesStatus(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	ctx := context.Background()
	f.Exec(t, "UPDATE issue SET status='in_progress' WHERE id=$1", issue)
	source := f.Task(t, agent, testutil.Cols{
		"issue_id": issue, "status": "completed", "workflow_step": "agent_review",
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
	})
	w, err := s.Create(ctx, issue, parseTestUUID(t, f.UserID), parseTestUUID(t, source),
		WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 1, Instruction: "retry the move to agent review"})
	if err != nil {
		t.Fatal(err)
	}
	f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id=$1", w.ID)
	wakeDispatch(t, s, w)
	got, _ := f.q.GetIssueWakeup(ctx, db.GetIssueWakeupParams{ID: w.ID, WorkspaceID: w.WorkspaceID})
	task, err := f.q.GetAgentTask(ctx, got.LastTaskID)
	if err != nil {
		t.Fatalf("wakeup did not queue a run: %v", err)
	}
	if task.WorkflowStep.String != "in_progress" {
		t.Fatalf("wakeup from a stale run works on %q, want the issue's in_progress", task.WorkflowStep.String)
	}
}

// A retried workflow handoff keeps its brief, as a retried wakeup keeps its
// prompt; a row from before workflow steps drops its retired note.
func TestRetryKeepsWorkflowHandoffBrief(t *testing.T) {
	f, _, issue, agent := wakeFixture(t)
	ctx := context.Background()
	runtime := testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")
	retry := func(cols testutil.Cols) db.AgentTaskQueue {
		t.Helper()
		cols["issue_id"], cols["status"], cols["runtime_id"] = issue, "failed", runtime
		parent := f.Task(t, agent, cols)
		child, err := f.q.CreateRetryTask(ctx, db.CreateRetryTaskParams{ID: parseTestUUID(t, parent)})
		if err != nil {
			t.Fatal(err)
		}
		f.Cleanup(t, "DELETE FROM agent_task_queue WHERE id=$1", child.ID)
		f.Exec(t, "UPDATE agent_task_queue SET status='cancelled' WHERE id=$1", child.ID)
		return child
	}
	if got := retry(testutil.Cols{"handoff_note": "This project's workflow — Delivery", "workflow_step": "in_progress"}); got.HandoffNote != (pgtype.Text{String: "This project's workflow — Delivery", Valid: true}) || got.WorkflowStep.String != "in_progress" {
		t.Fatalf("retry lost the handoff brief or step: %+v / %+v", got.HandoffNote, got.WorkflowStep)
	}
	if got := retry(testutil.Cols{"handoff_note": "retired assignment note"}); got.HandoffNote.Valid {
		t.Fatalf("retry revived a retired note: %q", got.HandoffNote.String)
	}
}

func TestManualRerunBindsToCurrentWorkflowStep(t *testing.T) {
	f, _, issue, agent := wakeFixture(t)
	ctx := context.Background()
	source := f.Task(t, agent, testutil.Cols{
		"issue_id": issue, "status": "failed", "workflow_step": "in_progress",
		"session_id": "existing-provider-session",
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
	})
	f.Exec(t, "UPDATE issue SET status='blocked',assignee_type='agent',assignee_id=$2 WHERE id=$1", issue, agent)
	rerun, err := f.svc.TaskSvc.RerunIssue(ctx, issue, parseTestUUID(t, source), pgtype.UUID{}, parseTestUUID(t, f.UserID), false, func(db.Agent) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if rerun.WorkflowStep.String != "blocked" || rerun.RerunOfTaskID != parseTestUUID(t, source) {
		t.Fatalf("manual rerun must bind to the current step while retaining its source: step=%q source=%v", rerun.WorkflowStep.String, rerun.RerunOfTaskID)
	}
	original, err := f.q.GetAgentTask(ctx, parseTestUUID(t, source))
	if err != nil {
		t.Fatal(err)
	}
	if original.WorkflowStep.String != "in_progress" {
		t.Fatalf("manual rerun rebound its source to %q", original.WorkflowStep.String)
	}
}

func TestJoinedWakeupKeepsTheWaitingRunsWorkflowStep(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	w := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "event", EventTypes: []string{"comment.created"}, Instruction: "Inspect the reply"})
	waiting := wakeWaitingRun(t, f, issue, agent, f.UserID)
	f.Exec(t, "UPDATE agent_task_queue SET workflow_step='todo' WHERE id=$1", waiting)
	f.Exec(t, "UPDATE issue SET status='blocked' WHERE id=$1", issue)
	f.Comment(t, util.UUIDToString(issue), "a reply")
	wakeDispatch(t, s, w)
	if notes := wakeClaim(t, f, s, waiting); notes == "" {
		t.Fatal("wakeup did not join the waiting run")
	}
	task, err := f.q.GetAgentTask(context.Background(), parseTestUUID(t, waiting))
	if err != nil {
		t.Fatal(err)
	}
	if task.WorkflowStep.String != "todo" {
		t.Fatalf("joined wakeup rebound its waiting run to %q", task.WorkflowStep.String)
	}
}

// When a closeout run registers a blocker wakeup before parking the issue in
// blocked in that same turn, the registering run's own workflow_step advances to
// blocked. Even if issue_wakeup.workflow_step still holds the pre-park status
// (for example on a wakeup registered before deploy), firing the wakeup binds
// its run to blocked rather than treating the registering run's own move as an
// external move. An external move (where source.workflow_step stayed at merged)
// still keeps merged so workflow_step_moved protects external holds.
func TestWakeupFollowsRegisteringRunsStepIntoBlocked(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	ctx := context.Background()

	f.Exec(t, `INSERT INTO issue_status (workspace_id, key, name, description, category, color, position) VALUES ($1, 'merged', 'Code Accepted', '', 'started', '#6366f1', 1000) ON CONFLICT (workspace_id, key) DO NOTHING`, f.WorkspaceID)
	f.Cleanup(t, `DELETE FROM issue_status WHERE workspace_id=$1 AND key='merged'`, f.WorkspaceID)

	f.Exec(t, "UPDATE issue SET status='merged' WHERE id=$1", issue)
	source := f.Task(t, agent, testutil.Cols{
		"issue_id": issue, "status": "running", "workflow_step": "merged",
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
	})
	selfParked, err := s.Create(ctx, issue, parseTestUUID(t, f.UserID), parseTestUUID(t, source),
		WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 1, Instruction: "verify post-merge sync and close"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate the same run parking the issue in blocked after arming its wakeup:
	// advanceRunStep updates source.workflow_step to blocked.
	f.Exec(t, "UPDATE issue SET status='blocked' WHERE id=$1", issue)
	f.Exec(t, "UPDATE agent_task_queue SET status='completed', workflow_step='blocked' WHERE id=$1", source)
	f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id=$1", selfParked.ID)
	wakeDispatch(t, s, selfParked)

	got, _ := f.q.GetIssueWakeup(ctx, db.GetIssueWakeupParams{ID: selfParked.ID, WorkspaceID: selfParked.WorkspaceID})
	task, err := f.q.GetAgentTask(ctx, got.LastTaskID)
	if err != nil {
		t.Fatalf("wakeup did not queue a run: %v", err)
	}
	if task.WorkflowStep.String != "blocked" {
		t.Fatalf("wakeup from run that parked issue in blocked got step %q, want blocked", task.WorkflowStep.String)
	}
}
