-- name: InsertAskGuardEvent :one
-- A conflict on the operation key returns no row; the caller reads the
-- existing event with GetAskGuardEventByOperation.
INSERT INTO ask_guard_event (id, workspace_id, issue_id, task_id, operation_kind, payload_sha256, mode, member_id, source_text, comment_id, parent_comment_id, root_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, sqlc.narg('comment_id'), sqlc.narg('parent_comment_id'), COALESCE((SELECT root.id FROM ask_repair_root root WHERE root.repair_task_id = $4), $1))
ON CONFLICT (task_id, operation_kind, payload_sha256, mode) DO NOTHING
RETURNING *;

-- name: GetAskGuardEventByOperation :one
SELECT * FROM ask_guard_event
WHERE task_id = $1 AND operation_kind = $2 AND payload_sha256 = $3 AND mode = $4;

-- name: ListAskGuardIntentTargets :many
-- S3: every unconsumed target of a sealed intent whose run has ended and that
-- has no event yet, whether or not other targets of the intent were consumed.
-- No age cutoff: a run can end long after its intent was sealed, and a worker
-- can be down for days. The NOT EXISTS makes a handled intent drop out; the
-- batch limit bounds one pass.
SELECT intent.id AS intent_id, intent.workspace_id, intent.issue_id, intent.task_id, target.human_user_id,
       COALESCE(NULLIF(workspace.settings->'run_guards'->>'ask', ''), workspace.settings->>'ask_guard_mode')::text AS mode
FROM decision_intent intent
JOIN workspace ON workspace.id = intent.workspace_id
  AND COALESCE(NULLIF(workspace.settings->'run_guards'->>'ask', ''), workspace.settings->>'ask_guard_mode') IN ('warn', 'block')
JOIN decision_intent_target target ON target.decision_intent_id = intent.id AND target.consumed_at IS NULL
JOIN agent_task_queue task ON task.id = intent.task_id AND task.status IN ('completed', 'failed', 'cancelled')
JOIN issue ON issue.id = intent.issue_id AND issue.workspace_id = intent.workspace_id
WHERE intent.sealed_at IS NOT NULL AND intent.closed_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM ask_guard_event event WHERE event.intent_id = intent.id AND event.member_id = target.human_user_id)
ORDER BY intent.id, target.human_user_id
LIMIT LEAST(GREATEST(sqlc.arg('batch_size')::int, 0), 100);

-- name: InsertAskGuardIntentTargetEvent :one
-- One event per intent target. A conflict (another pass won) returns no row.
INSERT INTO ask_guard_event (id, workspace_id, issue_id, task_id, operation_kind, payload_sha256, mode, intent_id, member_id, root_id)
VALUES ($1, $2, $3, $4, 'intent_target', $5, $6, $7, $8, COALESCE((SELECT root.id FROM ask_repair_root root WHERE root.repair_task_id = $4), $1))
ON CONFLICT DO NOTHING
RETURNING *;

-- name: ListAskGuardRecoverableEvents :many
-- Open block events whose source task has ended: the work for the recovery
-- notice. The task and the event can commit in either order; a task still
-- running is picked up by a later pass.
SELECT event.* FROM ask_guard_event event
JOIN agent_task_queue task ON task.id = event.task_id AND task.status IN ('completed', 'failed', 'cancelled')
WHERE event.mode = 'block' AND event.cleared_at IS NULL
ORDER BY event.id
LIMIT LEAST(GREATEST(sqlc.arg('batch_size')::int, 0), 100);

-- name: GetAskGuardEventForMember :one
-- The event a request recovers: same issue, same member. A request for A
-- never matches an event for B. An event with no member (an unfiltered
-- wakeup) matches only the task that its root admitted as the repair run,
-- while that root is still admitted.
SELECT * FROM ask_guard_event event
WHERE event.id = $1 AND event.workspace_id = $2 AND event.issue_id = $3
  AND (event.member_id = $4 OR (event.member_id IS NULL AND EXISTS (
        SELECT 1 FROM ask_repair_root root
        WHERE root.id = event.id AND root.workspace_id = event.workspace_id
          AND root.state = 'admitted' AND root.repair_task_id = sqlc.arg('task_id'))));

-- name: ClearAskGuardEvent :exec
UPDATE ask_guard_event SET cleared_at = clock_timestamp(), cleared_by_request_id = $2
WHERE id = $1 AND cleared_at IS NULL;

-- name: ServeAskGuardEventByOpenCard :exec
-- An open card of the same person, class and scope already serves the event:
-- clear it without naming a clearing request, which stays free for its own event.
UPDATE ask_guard_event SET cleared_at = clock_timestamp()
WHERE id = $1 AND cleared_at IS NULL;

-- name: ListNotifyOnlyClearableAskGuardEvents :many
-- Open block events that a --notify-only comment from this task may clear
-- (CHE-7438, CHE-10352): the task's own events on the issue, and the root event
-- of the repair run this task is. The source text lets the caller skip a source
-- that names a member the comment does not. Only the comment guards open such events.
SELECT event.id, COALESCE(event.source_text, '')::text AS source
FROM ask_guard_event event
WHERE event.workspace_id = $1 AND event.issue_id = $2 AND event.mode = 'block'
  AND event.cleared_at IS NULL
  AND event.operation_kind IN ('comment', 'comment_ask', 'comment_edit')
  AND (event.task_id = sqlc.arg('task_id') OR EXISTS (
        SELECT 1 FROM ask_repair_root root
        WHERE root.id = event.id AND root.workspace_id = event.workspace_id
          AND root.state = 'admitted' AND root.repair_task_id = sqlc.arg('task_id')))
FOR UPDATE OF event;

-- name: ClearAskGuardEventByComment :exec
UPDATE ask_guard_event SET cleared_at = clock_timestamp(), cleared_by_comment_id = $2
WHERE id = $1 AND cleared_at IS NULL;

-- name: ServeAskGuardEventsForRequest :exec
-- One request serves older events for its person and issue across runs.
UPDATE ask_guard_event SET cleared_at = clock_timestamp()
WHERE workspace_id = $1 AND issue_id = $2 AND member_id = $3
  AND created_at <= sqlc.arg('requested_at') AND cleared_at IS NULL;

-- name: ListMemberlessAskEventsForRequest :many
-- Legacy comment events may identify a single person only in their source.
SELECT id, COALESCE(source_text, '')::text AS source FROM ask_guard_event
WHERE workspace_id = $1 AND issue_id = $2 AND member_id IS NULL
  AND operation_kind IN ('comment', 'comment_ask', 'comment_edit')
  AND created_at <= sqlc.arg('requested_at') AND cleared_at IS NULL
ORDER BY id;

-- name: GetEarlierRequestOfTaskForMember :one
-- The first request the task opened to the person on the issue, other than the
-- one named: what makes a repair run's --recovers request a duplicate.
SELECT request.id FROM decision_request request
JOIN decision_intent intent ON intent.id = request.decision_intent_id AND intent.workspace_id = request.workspace_id
WHERE request.workspace_id = $1 AND request.issue_id = $2 AND request.human_user_id = $3
  AND intent.task_id = $4 AND request.id <> $5
ORDER BY request.created_at, request.id
LIMIT 1;
