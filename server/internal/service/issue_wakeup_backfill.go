package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// wakeupBackfillLimit bounds how many already-recorded events one
// registration replays per event type. Receipts of one type coalesce, so more
// would only repeat the same input. The bound applies after the rule's own
// cheap filters (see the candidate queries): events capture_issue_wakeup would
// refuse never use up the budget and hide an eligible one.
const wakeupBackfillLimit = 20

// backfillMissedEvents replays the events a new event rule would have received
// had it existed when its creating run started (CHE-12368). An agent often
// registers a rule for a fact that its own action already caused or that
// another actor produced a moment earlier; without a replay the rule waits for
// a second event that never comes.
//
// The window opens at the creating run's started_at and never earlier, so
// history from before the run stays ignored. Only a run of this issue that has
// started opens a window; a registration with no run, or with a run of another
// issue, replays nothing. Only fact types whose history is durable can be
// replayed: comment.created (the comment table) and the terminal task events
// (agent_task_queue). Every other type stays edge-triggered.
//
// Replay goes through capture_issue_wakeup limited to this rule, so actor,
// agent, task and decision filters, the creating run's own events, budget
// recovery and coalescing apply exactly as they do to a live event. It returns
// how many inputs the rule now holds that were not there before.
func (s *IssueWakeupService) backfillMissedEvents(ctx context.Context, tx pgx.Tx, w db.IssueWakeup, source pgtype.UUID) (int, error) {
	if !source.Valid || w.Kind != "event" || !w.Enabled || len(w.Condition) > 0 {
		return 0, nil
	}
	var sourceIssue pgtype.UUID
	var startedAt pgtype.Timestamptz
	err := tx.QueryRow(ctx, "SELECT issue_id,started_at FROM agent_task_queue WHERE id=$1", source).Scan(&sourceIssue, &startedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if sourceIssue != w.IssueID || !startedAt.Valid {
		return 0, nil
	}
	// A rule bound to a decision request fires only on that request's answer.
	if w.DecisionRequestID.Valid {
		return 0, nil
	}
	before, err := pendingReceiptCount(ctx, tx, w.ID)
	if err != nil {
		return 0, err
	}
	if slices.Contains(w.EventTypes, "comment.created") {
		if err := backfillComments(ctx, tx, w, startedAt.Time); err != nil {
			return 0, err
		}
	}
	if !w.FilterTaskID.Valid {
		if err := backfillTerminalRuns(ctx, tx, w, source, startedAt.Time); err != nil {
			return 0, err
		}
	}
	after, err := pendingReceiptCount(ctx, tx, w.ID)
	if err != nil {
		return 0, err
	}
	return max(after-before, 0), nil
}

func pendingReceiptCount(ctx context.Context, tx pgx.Tx, id pgtype.UUID) (int, error) {
	var n int
	err := tx.QueryRow(ctx, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND processed_at IS NULL", id).Scan(&n)
	return n, err
}

// replayEvent hands one recorded fact to capture_issue_wakeup for this rule
// only. The payload carries the fact's own time, not the replay's.
func replayEvent(ctx context.Context, tx pgx.Tx, w db.IssueWakeup, eventType, key string, agent, task pgtype.UUID, occurredAt time.Time, payload map[string]any) error {
	payload["occurred_at"] = occurredAt.UTC().Format(time.RFC3339Nano)
	payload["registration_snapshot"], payload["backfilled"] = true, true
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "SELECT capture_issue_wakeup($1,$2,$3,$4,$5,$6::jsonb,ARRAY[$7]::uuid[])", w.IssueID, eventType, key, agent, task, string(raw), w.ID)
	return err
}

func backfillComments(ctx context.Context, tx pgx.Tx, w db.IssueWakeup, since time.Time) error {
	// The thread is the root of the parent chain, as the live trigger computes it.
	rows, err := tx.Query(ctx, `SELECT c.id,c.parent_id,c.author_type,c.author_id,c.source_task_id,c.created_at,
			COALESCE((WITH RECURSIVE a AS (
				SELECT id,parent_id,1 AS d FROM comment WHERE id=c.parent_id AND issue_id=c.issue_id AND workspace_id=c.workspace_id
				UNION ALL SELECT p.id,p.parent_id,a.d+1 FROM comment p JOIN a ON p.id=a.parent_id WHERE p.issue_id=c.issue_id AND p.workspace_id=c.workspace_id AND a.d<256
			) SELECT id FROM a ORDER BY d DESC LIMIT 1),c.id)
		FROM comment c
		WHERE c.issue_id=$1 AND c.workspace_id=$2 AND c.created_at>=$3 AND c.deleted_at IS NULL AND NOT c.github_notify_only
		  AND c.source_task_id IS DISTINCT FROM $5::uuid
		  AND ($6::uuid IS NULL OR (c.author_type='agent' AND c.author_id=$6::uuid))
		  AND ($7::text IS NULL OR (c.author_type=$7::text AND ($8::uuid IS NULL OR c.author_id=$8::uuid)))
		  AND ($9::uuid IS NULL OR c.source_task_id=$9::uuid)
		ORDER BY c.created_at,c.id LIMIT $4`, w.IssueID, w.WorkspaceID, since, wakeupBackfillLimit,
		w.SourceTaskID, w.FilterAgentID, w.FilterActorType, w.FilterActorID, w.FilterTaskID)
	if err != nil {
		return err
	}
	type comment struct {
		id, parent, author, source, thread pgtype.UUID
		authorType                         string
		createdAt                          time.Time
	}
	var found []comment
	for rows.Next() {
		var c comment
		if err := rows.Scan(&c.id, &c.parent, &c.authorType, &c.author, &c.source, &c.createdAt, &c.thread); err != nil {
			rows.Close()
			return err
		}
		found = append(found, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range found {
		agent := pgtype.UUID{}
		if c.authorType == "agent" {
			agent = c.author
		}
		payload := map[string]any{
			"comment_id": util.UUIDToString(c.id), "parent_comment_id": optionalUUID(c.parent), "thread_id": util.UUIDToString(c.thread),
			"author_type": c.authorType, "author_id": util.UUIDToString(c.author), "actor_type": c.authorType, "actor_id": util.UUIDToString(c.author),
		}
		if err := replayEvent(ctx, tx, w, "comment.created", util.UUIDToString(c.id), agent, c.source, c.createdAt, payload); err != nil {
			return err
		}
	}
	return nil
}

func backfillTerminalRuns(ctx context.Context, tx pgx.Tx, w db.IssueWakeup, source pgtype.UUID, since time.Time) error {
	var statuses []string
	for _, status := range []string{"completed", "failed", "cancelled"} {
		if slices.Contains(w.EventTypes, "task."+status) {
			statuses = append(statuses, status)
		}
	}
	if len(statuses) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id,agent_id,status,completed_at,retry_of_task_id,rerun_of_task_id FROM agent_task_queue
		WHERE issue_id=$1 AND id<>$2 AND status=ANY($3) AND completed_at>=$4
		  AND ($6::uuid IS NULL OR agent_id=$6::uuid)
		  AND ($7::text IS NULL OR ($7::text='agent' AND ($8::uuid IS NULL OR agent_id=$8::uuid)))
		ORDER BY completed_at,id LIMIT $5`, w.IssueID, source, statuses, since, wakeupBackfillLimit,
		w.FilterAgentID, w.FilterActorType, w.FilterActorID)
	if err != nil {
		return err
	}
	type run struct {
		id, agent, retryOf, rerunOf pgtype.UUID
		status                      string
		completedAt                 time.Time
	}
	var found []run
	for rows.Next() {
		var r run
		if err := rows.Scan(&r.id, &r.agent, &r.status, &r.completedAt, &r.retryOf, &r.rerunOf); err != nil {
			rows.Close()
			return err
		}
		found = append(found, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range found {
		payload := map[string]any{
			"task_id": util.UUIDToString(r.id), "agent_id": util.UUIDToString(r.agent), "status": r.status,
			"retry_of_task_id": optionalUUID(r.retryOf), "rerun_of_task_id": optionalUUID(r.rerunOf),
		}
		if err := replayEvent(ctx, tx, w, "task."+r.status, util.UUIDToString(r.id)+":"+r.status, r.agent, r.id, r.completedAt, payload); err != nil {
			return err
		}
	}
	return nil
}

func optionalUUID(id pgtype.UUID) any {
	if !id.Valid {
		return nil
	}
	return util.UUIDToString(id)
}
