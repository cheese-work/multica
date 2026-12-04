package main

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestObserveOrphanedAtRunEndDoesNotMutate(t *testing.T) {
	ctx := context.Background()
	fx := testutil.New(testPool, testWorkspaceID, testUserID)
	runtimeID := fx.Runtime(t, "orphan shadow test runtime")
	agentID := fx.Agent(t, "orphan shadow test agent", runtimeID)
	workflowID := fx.Insert(t, "issue_workflow", testutil.Cols{
		"workspace_id":       testWorkspaceID,
		"name":               "orphan shadow test workflow",
		"initial_status_key": "todo",
		"steps":              testutil.Raw(`'[{"status_key":"todo","handler":{"type":"agent","id":"` + agentID + `"}}]'::jsonb`),
	})
	projectID := fx.Project(t, issueworkflow.OrphanedAtRunEndPilotProject, testutil.Cols{"status": "in_progress"})
	issueID := fx.Issue(t, "orphan shadow test issue", testutil.Cols{
		"status": "todo", "project_id": projectID, "workflow_id": workflowID,
	})
	taskID := fx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "completed",
	})

	type snapshot struct {
		issueStatus, taskStatus                string
		activeTasks, wakeups, decisionRequests int64
	}
	snapshotState := func() snapshot {
		t.Helper()
		var got snapshot
		if err := testPool.QueryRow(ctx, `SELECT status FROM issue WHERE id=$1`, issueID).Scan(&got.issueStatus); err != nil {
			t.Fatal(err)
		}
		if err := testPool.QueryRow(ctx, `SELECT status FROM agent_task_queue WHERE id=$1`, taskID).Scan(&got.taskStatus); err != nil {
			t.Fatal(err)
		}
		if err := testPool.QueryRow(ctx, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status IN ('queued','dispatched','running','waiting_local_directory')`, issueID).Scan(&got.activeTasks); err != nil {
			t.Fatal(err)
		}
		if err := testPool.QueryRow(ctx, `SELECT count(*) FROM issue_wakeup WHERE issue_id=$1`, issueID).Scan(&got.wakeups); err != nil {
			t.Fatal(err)
		}
		if err := testPool.QueryRow(ctx, `SELECT count(*) FROM decision_request WHERE issue_id=$1 AND status='open'`, issueID).Scan(&got.decisionRequests); err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := snapshotState()
	issueworkflow.ObserveOrphanedAtRunEnd(ctx, db.New(testPool), issueworkflow.OrphanedAtRunEndPilotProject, events.Event{
		Type: protocol.EventTaskCompleted, WorkspaceID: testWorkspaceID,
		Payload: map[string]any{"issue_id": issueID, "task_id": taskID, "status": "completed"},
	})
	if after := snapshotState(); after != before {
		t.Fatalf("observer mutated state: before=%+v after=%+v", before, after)
	}
}
