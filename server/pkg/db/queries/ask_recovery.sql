-- name: ListAskRecoveryEvents :many
-- Open block events whose source task has ended and that no earlier pass sent
-- to repair: the work for the recovery notice.
SELECT event.* FROM ask_guard_event event
JOIN agent_task_queue task ON task.id = event.task_id AND task.status IN ('completed', 'failed', 'cancelled')
WHERE event.mode = 'block' AND event.cleared_at IS NULL AND event.repair_reason IS NULL
ORDER BY event.id
LIMIT LEAST(GREATEST(sqlc.arg('batch_size')::int, 0), 100);

-- name: LockAskGuardEvent :one
SELECT * FROM ask_guard_event WHERE id = $1 AND workspace_id = $2 FOR UPDATE;

-- name: GetAskGuardEventSource :one
-- The stored source of an event: the text kept with the event, else the intent
-- comment of an intent target. Empty when the source was deleted.
SELECT COALESCE(event.source_text, comment.content, '')::text AS source
FROM ask_guard_event event
LEFT JOIN decision_intent intent ON intent.id = event.intent_id AND intent.workspace_id = event.workspace_id
LEFT JOIN comment ON comment.id = intent.comment_id AND comment.issue_id = event.issue_id AND comment.workspace_id = event.workspace_id
WHERE event.id = $1 AND event.workspace_id = $2;

-- name: SetAskGuardEventRepair :exec
UPDATE ask_guard_event SET repair_reason = $3
WHERE id = $1 AND workspace_id = $2 AND cleared_at IS NULL AND repair_reason IS NULL;

-- name: MarkAskGuardEventDelivered :execrows
UPDATE ask_guard_event SET cleared_at = clock_timestamp(), delivered_at = clock_timestamp()
WHERE id = $1 AND workspace_id = $2 AND cleared_at IS NULL;

-- name: InsertAskRecoveryNotice :one
INSERT INTO ask_recovery_notice (id, workspace_id, issue_id, event_id, member_id, chat_session_id, chat_message_id, comment_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (event_id) DO NOTHING
RETURNING *;

-- name: GetAskRecoveryNoticeByComment :one
SELECT * FROM ask_recovery_notice WHERE comment_id = $1 AND workspace_id = $2;

-- name: ListAskRecoveryNoticesByMessage :many
SELECT * FROM ask_recovery_notice WHERE chat_message_id = ANY($1::uuid[]) AND workspace_id = $2;

-- name: MarkAskRecoveryNoticeAnswered :exec
UPDATE ask_recovery_notice SET state = 'answered', answered_at = clock_timestamp()
WHERE id = $1 AND state = 'delivered';

-- name: ListDeliveredAskSnapshots :many
-- The comment text of every decision request the run that left the event
-- already sent to the member on the issue for the comment the event is about
-- (the request's source comment, or the comment of its intent): what reached
-- them. An event with no comment, or about another comment, matches nothing.
SELECT request.source_content_snapshot::text AS snapshot
FROM decision_request request
JOIN decision_intent intent ON intent.id = request.decision_intent_id AND intent.workspace_id = request.workspace_id
WHERE request.workspace_id = $1 AND request.issue_id = $2 AND request.human_user_id = $3 AND intent.task_id = $4
  AND (request.source_comment_id = $5 OR intent.comment_id = $5);

-- name: ServeAskGuardEvent :execrows
-- Closes an open event whose ask already reached the member, without marking a notice delivered.
UPDATE ask_guard_event SET cleared_at = clock_timestamp()
WHERE id = $1 AND workspace_id = $2 AND cleared_at IS NULL;

-- name: MemberPingStateOnIssue :one
-- One tag per ask (CHE-10352): what pings the member still holds on the issue.
-- open_card: an open decision card for them. open_notice: a delivered recovery
-- notice newer than their last answer. answered_at: their last comment or
-- decision answer on the issue (NULL when none); an agent comment that links
-- them counts as a ping only when it is newer.
WITH answered AS (
  SELECT GREATEST(
    (SELECT max(comment.created_at) FROM comment
      WHERE comment.workspace_id = sqlc.arg('workspace_id') AND comment.issue_id = sqlc.arg('issue_id')
        AND comment.author_type = 'member' AND comment.author_id = sqlc.arg('member_id') AND comment.deleted_at IS NULL),
    (SELECT max(answer.effective_at) FROM decision_answer answer
      JOIN decision_request request ON request.id = answer.decision_request_id
      WHERE request.workspace_id = sqlc.arg('workspace_id') AND request.issue_id = sqlc.arg('issue_id')
        AND request.human_user_id = sqlc.arg('member_id'))
  )::timestamptz AS at
)
SELECT
  EXISTS (SELECT 1 FROM decision_request request
    WHERE request.workspace_id = sqlc.arg('workspace_id') AND request.issue_id = sqlc.arg('issue_id')
      AND request.human_user_id = sqlc.arg('member_id') AND request.status = 'open')::boolean AS open_card,
  EXISTS (SELECT 1 FROM ask_recovery_notice notice, answered
    WHERE notice.workspace_id = sqlc.arg('workspace_id') AND notice.issue_id = sqlc.arg('issue_id')
      AND notice.member_id = sqlc.arg('member_id') AND notice.state = 'delivered'
      AND (answered.at IS NULL OR notice.delivered_at > answered.at))::boolean AS open_notice,
  (SELECT at FROM answered)::timestamptz AS answered_at;

-- name: ListAgentMemberLinkComments :many
-- Live agent comments on the issue that may link the member (a text prefilter:
-- the caller confirms a real link with the notification parser). since keeps
-- newer comments only; task keeps one run's comments. An intent or card comment
-- is not a ping: it waits for its card.
SELECT comment.id, comment.parent_id, comment.created_at, comment.content
FROM comment
WHERE comment.workspace_id = sqlc.arg('workspace_id') AND comment.issue_id = sqlc.arg('issue_id')
  AND comment.author_type = 'agent' AND comment.deleted_at IS NULL
  AND comment.decision_intent_id IS NULL AND comment.decision_request_id IS NULL
  AND (sqlc.narg('since')::timestamptz IS NULL OR comment.created_at > sqlc.narg('since')::timestamptz)
  AND (sqlc.narg('task_id')::uuid IS NULL OR comment.source_task_id = sqlc.narg('task_id')::uuid)
  AND comment.content ILIKE '%mention://member/' || sqlc.arg('member_id')::uuid::text || '%'
ORDER BY comment.created_at DESC, comment.id DESC
LIMIT 50;

-- name: TaskRequestedMember :one
-- True when the run opened a decision request for the member on the issue, in
-- any state.
SELECT EXISTS (
  SELECT 1 FROM decision_request request
  JOIN decision_intent intent ON intent.id = request.decision_intent_id AND intent.workspace_id = request.workspace_id
  WHERE request.workspace_id = $1 AND request.issue_id = $2 AND request.human_user_id = $3 AND intent.task_id = $4
)::boolean AS asked;

-- name: GetLatestTaskCommentOnIssue :one
-- The newest live comment the run posted on the issue: the thread it was in.
SELECT * FROM comment
WHERE workspace_id = $1 AND issue_id = $2 AND source_task_id = $3 AND deleted_at IS NULL
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListMemberAskRecordComments :many
-- The issue comments that carry a structured ask record for the member: the
-- comment of each recovery notice sent to them and of each decision card asked
-- of them, with when the record was made. A thread holding one is an ask thread
-- for the member even when its text links nobody.
SELECT notice.comment_id::uuid AS comment_id, notice.delivered_at::timestamptz AS at
FROM ask_recovery_notice notice
WHERE notice.workspace_id = $1 AND notice.issue_id = $2 AND notice.member_id = $3 AND notice.comment_id IS NOT NULL
UNION ALL
SELECT request.issue_comment_id::uuid, request.created_at::timestamptz
FROM decision_request request
WHERE request.workspace_id = $1 AND request.issue_id = $2 AND request.human_user_id = $3 AND request.issue_comment_id IS NOT NULL;
