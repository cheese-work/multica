-- name: LockDecisionSourceComment :one
SELECT * FROM comment
WHERE workspace_id = sqlc.arg('workspace_id') AND id = sqlc.arg('id') AND deleted_at IS NULL
FOR SHARE NOWAIT;

-- name: FindDecisionRequestRetry :one
SELECT request.* FROM decision_request request
JOIN decision_intent intent ON intent.id = request.decision_intent_id AND intent.workspace_id = request.workspace_id
WHERE request.authority = 'human' AND request.workspace_id = sqlc.arg('workspace_id')
  AND request.issue_id = sqlc.arg('issue_id') AND request.asking_agent_id = sqlc.arg('agent_id')
  AND intent.task_id = sqlc.arg('task_id') AND request.request_fingerprint = sqlc.arg('fingerprint')
  AND request.request_fingerprint <> '';

-- name: WithdrawOpenDecisionRequest :one
UPDATE decision_request
SET status = 'cancelled', cancel_reason = 'agent_withdrawn', withdraw_reason = sqlc.arg('reason'),
    withdrawn_at = clock_timestamp(), withdrawn_by_task_id = sqlc.narg('task_id'), withdrawn_by_user_id = sqlc.narg('user_id'),
    cancel_notice_posted_at = clock_timestamp()
WHERE authority = 'human' AND workspace_id = sqlc.arg('workspace_id') AND id = sqlc.arg('id') AND status = 'open'
RETURNING *;

-- name: SupersedeOpenDecisionRequest :one
UPDATE decision_request
SET status = 'superseded',
    superseded_by_decision_id = sqlc.arg('by_decision_id'),
    superseded_by_answer_id = sqlc.arg('by_answer_id'),
    superseded_reason = sqlc.arg('reason'),
    superseded_at = clock_timestamp(),
    superseded_by_task_id = sqlc.narg('task_id'),
    superseded_by_user_id = sqlc.narg('user_id'),
    cancel_notice_posted_at = clock_timestamp()
WHERE authority = 'human' AND workspace_id = sqlc.arg('workspace_id') AND id = sqlc.arg('id') AND status = 'open'
RETURNING *;

-- name: ListActiveDMFollowSessionsForIssue :many
-- Active native DMs of human_user_id that follow issue_id (unmuted dm_progress_follow)
-- or originated issue_id from a DM task, excluding exclude_session_id so the card's
-- own DM never receives a duplicate link banner.
WITH RECURSIVE seed_sessions AS (
    SELECT f.lineage_id AS session_id
    FROM dm_progress_follow f
    WHERE f.workspace_id = sqlc.arg('workspace_id')
      AND f.issue_id = sqlc.arg('issue_id')
      AND f.owner_user_id = sqlc.arg('human_user_id')
      AND f.state = 'active'
      AND f.muted_at IS NULL
    UNION
    SELECT t.chat_session_id AS session_id
    FROM issue i
    JOIN agent_task_queue t ON t.id = i.origin_id
    WHERE i.workspace_id = sqlc.arg('workspace_id')
      AND i.id = sqlc.arg('issue_id')
      AND i.origin_type = 'agent_create'
      AND t.chat_session_id IS NOT NULL
),
lineage AS (
    SELECT s.id, s.continued_into_session_id, 1 AS depth
    FROM chat_session s
    JOIN seed_sessions seed ON seed.session_id = s.id
    UNION ALL
    SELECT next_s.id, next_s.continued_into_session_id, l.depth + 1
    FROM lineage l
    JOIN chat_session next_s ON next_s.id = l.continued_into_session_id
    WHERE l.depth < 32
)
SELECT DISTINCT s.id, s.updated_at
FROM lineage l
JOIN chat_session s ON s.id = l.id
WHERE s.workspace_id = sqlc.arg('workspace_id')
  AND s.creator_id = sqlc.arg('human_user_id')
  AND s.status = 'active'
  AND s.continued_into_session_id IS NULL
  AND s.channel_origin_at IS NULL
  AND NOT s.is_agent_intro
  AND s.id <> sqlc.arg('exclude_session_id')
  AND NOT EXISTS (SELECT 1 FROM channel_chat_session_binding binding WHERE binding.chat_session_id = s.id)
  AND NOT EXISTS (SELECT 1 FROM decision_backing_lane backing WHERE backing.session_id = s.id)
ORDER BY s.updated_at DESC, s.id DESC
LIMIT 5;

-- name: GetDecisionAnswerReference :one
SELECT message.* FROM chat_message message
JOIN chat_session session ON session.id = message.chat_session_id
WHERE session.workspace_id = sqlc.arg('workspace_id') AND message.decision_answer_id = sqlc.arg('answer_id')
  AND message.message_kind = 'decision_reference'
ORDER BY message.created_at, message.id LIMIT 1;

-- name: HasDMDecisionBannerForOpenCardRoom :one
-- True when the DM already carries a "Decision needed" banner whose link opens
-- the room of another still-open card of this issue that lives in the same room
-- as the new card (card_session_id). That banner already reaches the new card, so
-- a second line adds nothing; a card in another room has no such banner and gets
-- its own (CHE-12589).
SELECT EXISTS (
    SELECT 1
    FROM decision_request r
    JOIN chat_message m ON m.chat_session_id = sqlc.arg('chat_session_id')
      AND m.role = 'assistant'
      AND m.message_kind = 'decision_reference'
      AND position('session=' || r.chat_session_id::text IN m.content) > 0
    WHERE r.authority = 'human' AND r.workspace_id = sqlc.arg('workspace_id') AND r.issue_id = sqlc.arg('issue_id')
      AND r.status = 'open' AND r.id <> sqlc.arg('exclude_request_id')
      AND r.chat_session_id = sqlc.arg('card_session_id')
)::boolean;
