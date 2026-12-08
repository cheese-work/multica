package service

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-11109: when a direct/step run is enqueued behind an active running task
// at the same PR head, any older queued same-head comment runs for the same
// (issue, agent, squad role) must be absorbed into the step run's
// coalesced_comment_ids and cancelled so at most 1 queued follow-up exists per
// (issue, agent, head_sha), while different-head runs stay isolated (TEN-356).

func TestDirectEnqueueAbsorbsQueuedSameHeadCommentRuns_CHE11109(t *testing.T) {
	ctx := context.Background()
	pool := newHeadShaDedupPool(t)
	fx := createHeadShaDedupFixture(t, ctx, pool, "che11109-head-1", "open")

	if _, err := pool.Exec(ctx, `
		UPDATE issue SET status = 'in_progress', assignee_type = 'agent', assignee_id = $2 WHERE id = $1
	`, fx.issueID, fx.agentID); err != nil {
		t.Fatalf("assign issue: %v", err)
	}

	q := db.New(pool)
	issue, err := q.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatalf("get issue: %v", err)
	}

	insertComment := func(body string) pgtype.UUID {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type)
			VALUES ($1, $2, 'member', $3, $4, 'comment')
			RETURNING id
		`, issue.ID, issue.WorkspaceID, issue.CreatorID, body).Scan(&id); err != nil {
			t.Fatalf("insert comment: %v", err)
		}
		return util.MustParseUUID(id)
	}

	rootRunning := insertComment("running thread")
	rootA := insertComment("thread A request")
	rootB := insertComment("thread B request")

	// Seed Run 1 as currently running for (issue, agent) at the same head.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_task_queue (
			agent_id, runtime_id, issue_id, trigger_comment_id, delivered_comment_ids,
			status, priority, context, started_at
		)
		VALUES ($1, $2, $3, $4, ARRAY[$4::uuid], 'running', 0, '{"head_sha":"che11109-head-1"}'::jsonb, now())
	`, fx.agentID, fx.runtimeID, fx.issueID, rootRunning); err != nil {
		t.Fatalf("seed running task: %v", err)
	}

	svc := NewTaskService(q, pool, nil, events.New())

	// Two separate root-thread comment tasks queued behind Run 1 at the same head.
	taskA, err := svc.EnqueueTaskForIssue(ctx, issue, rootA)
	if err != nil {
		t.Fatalf("enqueue thread A: %v", err)
	}
	taskB, err := svc.EnqueueTaskForIssue(ctx, issue, rootB)
	if err != nil {
		t.Fatalf("enqueue thread B: %v", err)
	}

	// Direct status-transition enqueue arrives at the same PR head before Run 1 finishes.
	directTask, err := svc.EnqueueTaskForIssue(ctx, issue)
	if err != nil {
		t.Fatalf("enqueue direct task: %v", err)
	}
	if directTask.TriggerCommentID.Valid {
		t.Fatalf("direct task must keep empty trigger_comment_id, got %s", util.UUIDToString(directTask.TriggerCommentID))
	}

	// Only 1 queued follow-up task may exist at this head.
	tasks, err := q.ListTasksByIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	var queued []db.AgentTaskQueue
	for _, task := range tasks {
		if task.Status == "queued" {
			queued = append(queued, task)
		}
	}
	if len(queued) != 1 {
		t.Fatalf("queued tasks = %d, want 1 (direct task absorbing threads A and B)", len(queued))
	}
	if queued[0].ID != directTask.ID {
		t.Fatalf("surviving queued task = %s, want direct task %s", util.UUIDToString(queued[0].ID), util.UUIDToString(directTask.ID))
	}
	var coalesced []string
	for _, cid := range queued[0].CoalescedCommentIds {
		coalesced = append(coalesced, util.UUIDToString(cid))
	}
	if !slices.Contains(coalesced, util.UUIDToString(rootA)) || !slices.Contains(coalesced, util.UUIDToString(rootB)) {
		t.Fatalf("direct task coalesced_comment_ids = %v, want both rootA (%s) and rootB (%s)",
			coalesced, util.UUIDToString(rootA), util.UUIDToString(rootB))
	}

	for _, absorbedID := range []pgtype.UUID{taskA.ID, taskB.ID} {
		row, err := q.GetAgentTask(ctx, absorbedID)
		if err != nil {
			t.Fatalf("get absorbed task %s: %v", util.UUIDToString(absorbedID), err)
		}
		if row.Status != "cancelled" {
			t.Fatalf("absorbed task %s status = %s, want cancelled", util.UUIDToString(absorbedID), row.Status)
		}
	}
}

func TestDirectEnqueuePreservesDifferentHeadCommentRun_TEN356_CHE11109(t *testing.T) {
	ctx := context.Background()
	pool := newHeadShaDedupPool(t)
	fx := createHeadShaDedupFixture(t, ctx, pool, "che11109-head-old", "open")

	if _, err := pool.Exec(ctx, `
		UPDATE issue SET status = 'in_progress', assignee_type = 'agent', assignee_id = $2 WHERE id = $1
	`, fx.issueID, fx.agentID); err != nil {
		t.Fatalf("assign issue: %v", err)
	}

	q := db.New(pool)
	issue, err := q.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatalf("get issue: %v", err)
	}

	var rootOldStr string
	if err := pool.QueryRow(ctx, `
		INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type)
		VALUES ($1, $2, 'member', $3, 'review old head', 'comment')
		RETURNING id
	`, issue.ID, issue.WorkspaceID, issue.CreatorID).Scan(&rootOldStr); err != nil {
		t.Fatalf("insert comment: %v", err)
	}
	rootOld := util.MustParseUUID(rootOldStr)

	svc := NewTaskService(q, pool, nil, events.New())

	oldCommentTask, err := svc.EnqueueTaskForIssue(ctx, issue, rootOld)
	if err != nil {
		t.Fatalf("enqueue old-head comment task: %v", err)
	}

	// Advance linked PR to a new head SHA (TEN-356).
	if _, err := pool.Exec(ctx, `
		UPDATE github_pull_request SET head_sha = 'che11109-head-new'
		WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)
	`, fx.issueID); err != nil {
		t.Fatalf("advance head_sha: %v", err)
	}

	newDirectTask, err := svc.EnqueueTaskForIssue(ctx, issue)
	if err != nil {
		t.Fatalf("enqueue new-head direct task: %v", err)
	}

	// Different heads must stay isolated: old comment task stays queued and new direct task does not absorb it.
	oldRow, err := q.GetAgentTask(ctx, oldCommentTask.ID)
	if err != nil {
		t.Fatalf("get old comment task: %v", err)
	}
	if oldRow.Status != "queued" {
		t.Fatalf("old-head comment task status = %s, want queued (TEN-356 isolation)", oldRow.Status)
	}
	newRow, err := q.GetAgentTask(ctx, newDirectTask.ID)
	if err != nil {
		t.Fatalf("get new direct task: %v", err)
	}
	if len(newRow.CoalescedCommentIds) != 0 {
		t.Fatalf("new-head direct task absorbed old-head comments: %v", newRow.CoalescedCommentIds)
	}
}
