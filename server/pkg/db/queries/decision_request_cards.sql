-- name: ListDecisionRequestCards :many
SELECT request.id AS request_id, message.id AS message_id, request.issue_id,
    COALESCE(workspace.issue_prefix, 'MUL')::text AS issue_prefix, issue.number AS issue_number, issue.title AS issue_title,
    source.id AS source_comment_id, request.ask, request.status, request.created_at,
    request.withdraw_reason, request.cancel_reason, request.options,
    request.superseded_by_decision_id, request.superseded_by_answer_id, request.superseded_reason, request.superseded_at,
    (request.ask_json IS NOT NULL)::boolean AS has_ask_json, COALESCE(request.ask_json->>'recommendation', '')::text AS recommendation,
    COALESCE(request.superseded_at, request.withdrawn_at, request.cancel_notice_posted_at) AS withdrawn_at,
    record.issue_comment_id AS record_comment_id,
    request.covers_request_ids, request.answered_by_batch_request_id, request.batch_id,
    last_answer.id AS answer_id, last_answer.created_at AS answer_created_at, last_answer.effective_at AS answer_effective_at, last_answer.woken_at AS answer_woken_at,
    last_answer.wake_outcome AS answer_wake_outcome, last_answer.disclaimed_at AS answer_disclaimed_at,
    last_answer.chosen_option_index AS answer_chosen_option_index, last_answer.undo_until AS answer_undo_until,
    COALESCE(asker.name, '')::text AS asking_agent_name,
    pickup.id AS pickup_task_id, COALESCE(pickup.agent_name, '')::text AS pickup_agent_name
FROM decision_request request
JOIN issue ON issue.id = request.issue_id AND issue.workspace_id = request.workspace_id
JOIN workspace ON workspace.id = request.workspace_id
JOIN chat_message message ON message.chat_session_id = request.chat_session_id
    AND (message.id = request.ping_message_id OR request.id = ANY(message.decision_request_ids))
LEFT JOIN agent asker ON asker.id = request.asking_agent_id AND asker.workspace_id = request.workspace_id
LEFT JOIN comment source ON source.id = request.source_comment_id
    AND source.workspace_id = request.workspace_id AND source.issue_id = request.issue_id AND source.deleted_at IS NULL
LEFT JOIN decision_answer record ON record.decision_request_id = request.id AND request.status = 'answered'
    AND record.disclaimed_at IS NULL
LEFT JOIN LATERAL (
    SELECT answer.id, answer.created_at, answer.effective_at, answer.woken_at, answer.wake_outcome, answer.disclaimed_at, answer.chosen_option_index, answer.undo_until, answer.issue_comment_id
    FROM decision_answer answer WHERE answer.decision_request_id = request.id
    ORDER BY answer.created_at DESC, answer.id DESC LIMIT 1
) last_answer ON true
-- The run that resumed the issue: one that started and carries the record, else the first started run on the issue after it.
LEFT JOIN LATERAL (
    SELECT task.id, agent.name AS agent_name
    FROM agent_task_queue task
    JOIN agent ON agent.id = task.agent_id AND agent.workspace_id = request.workspace_id
    WHERE task.issue_id = request.issue_id AND last_answer.id IS NOT NULL AND task.started_at IS NOT NULL
        AND (task.trigger_comment_id = last_answer.issue_comment_id
            OR last_answer.issue_comment_id = ANY(task.coalesced_comment_ids)
            OR task.created_at >= last_answer.created_at)
    ORDER BY (task.trigger_comment_id = last_answer.issue_comment_id OR last_answer.issue_comment_id = ANY(task.coalesced_comment_ids)) DESC NULLS LAST,
        task.created_at, task.id
    LIMIT 1
) pickup ON true
WHERE request.authority = 'human' AND request.workspace_id = sqlc.arg('workspace_id')
    AND message.id = ANY(sqlc.arg('message_ids')::uuid[])
ORDER BY message.id, request.created_at, request.id;

-- name: ListOpenDecisionRequestsForHuman :many
SELECT request.id, request.issue_id,
    (COALESCE(NULLIF(workspace.issue_prefix, ''), 'MUL') || '-' || issue.number::text)::text AS issue_identifier,
    request.asking_agent_id, COALESCE(agent.name, '')::text AS asking_agent_name,
    request.ask, request.escalation_class, request.created_at,
    request.chat_session_id, request.ping_message_id AS message_id,
    request.options, request.source_comment_id, request.covers_request_ids
FROM decision_request request
JOIN issue ON issue.id = request.issue_id AND issue.workspace_id = request.workspace_id
JOIN workspace ON workspace.id = request.workspace_id
LEFT JOIN agent ON agent.id = request.asking_agent_id AND agent.workspace_id = request.workspace_id
WHERE request.authority = 'human' AND request.workspace_id = sqlc.arg('workspace_id')
    AND request.human_user_id = sqlc.arg('human_user_id')
    AND request.status = 'open'
    -- The pill and the DM badge count visible DMs only; the decisions screen reads by member (plan r4 3.7).
    AND NOT EXISTS (SELECT 1 FROM decision_backing_lane backing WHERE backing.session_id = request.chat_session_id)
    -- scope: NULL or 'all' = every open card; 'active' = cards whose issue is not in a paused/cancelled/completed
    -- project and not Readiness=parked; 'paused_parked' = the rest (CHE-12043).
    AND (sqlc.narg('scope')::text IS NULL OR sqlc.narg('scope')::text = 'all'
        OR (sqlc.narg('scope')::text = 'active' AND NOT decision_issue_inactive(request.workspace_id, request.issue_id))
        OR (sqlc.narg('scope')::text = 'paused_parked' AND decision_issue_inactive(request.workspace_id, request.issue_id)))
ORDER BY request.created_at, request.id;

-- name: CountOpenDecisionRequestsByScope :one
-- The three tab counts of the open-decisions list, same visibility rules as ListOpenDecisionRequestsForHuman.
SELECT
    count(*) FILTER (WHERE NOT decision_issue_inactive(request.workspace_id, request.issue_id))::int AS active,
    count(*) FILTER (WHERE decision_issue_inactive(request.workspace_id, request.issue_id))::int AS paused_parked,
    count(*)::int AS total
FROM decision_request request
WHERE request.authority = 'human' AND request.workspace_id = sqlc.arg('workspace_id')
    AND request.human_user_id = sqlc.arg('human_user_id')
    AND request.status = 'open'
    AND NOT EXISTS (SELECT 1 FROM decision_backing_lane backing WHERE backing.session_id = request.chat_session_id);

-- name: ListStaleOpenDecisionRequestIDs :many
-- Open cards the archive button would cancel. scope 'paused_parked' = inactive issue; 'older_than_days' = open for
-- at least that many days. Same visibility rules as the open list, so the confirm count matches the tab.
SELECT request.id
FROM decision_request request
WHERE request.authority = 'human' AND request.workspace_id = sqlc.arg('workspace_id')
    AND request.human_user_id = sqlc.arg('human_user_id')
    AND request.status = 'open'
    AND NOT EXISTS (SELECT 1 FROM decision_backing_lane backing WHERE backing.session_id = request.chat_session_id)
    AND ((sqlc.arg('scope')::text = 'paused_parked' AND decision_issue_inactive(request.workspace_id, request.issue_id))
        OR (sqlc.arg('scope')::text = 'older_than_days' AND request.created_at <= clock_timestamp() - make_interval(days => sqlc.arg('older_than_days')::int)))
ORDER BY request.created_at, request.id;

-- name: StampDecisionStaleArchiveAudit :exec
-- The audit trail of an archived card: who archived it and why.
UPDATE decision_request SET withdraw_reason = sqlc.arg('reason'), withdrawn_at = clock_timestamp(), withdrawn_by_user_id = sqlc.arg('user_id')
WHERE authority = 'human' AND workspace_id = sqlc.arg('workspace_id') AND id = sqlc.arg('id')
    AND status = 'cancelled' AND cancel_reason = 'stale_archived';

-- name: ListOpenDecisionAsksForHuman :many
-- Read-only projection for the open-asks read: first line of the ask and the
-- default text only, never options, answers, or the full ask.
SELECT request.id,
    (COALESCE(NULLIF(workspace.issue_prefix, ''), 'MUL') || '-' || issue.number::text)::text AS issue_identifier,
    request.issue_id, workspace.slug AS workspace_slug,
    COALESCE(NULLIF(split_part(btrim(request.ask_json->>'decision', E' \t\r\n'), E'\n', 1), ''), NULLIF(split_part(split_part(request.ask, E'**Decision**\n', 2), E'\n', 1), ''), split_part(request.ask, E'\n', 1))::text AS ask_headline,
    request.escalation_class, request.created_at, request.chat_session_id, request.ping_message_id,
    request.asking_agent_id, COALESCE(request.ask_json->>'default_if_no_reply', '')::text AS default_if_no_reply
FROM decision_request request
JOIN issue ON issue.id = request.issue_id AND issue.workspace_id = request.workspace_id
JOIN workspace ON workspace.id = request.workspace_id
WHERE request.workspace_id = sqlc.arg('workspace_id')
    AND request.human_user_id = sqlc.arg('human_user_id')
    AND request.status = 'open'
ORDER BY request.created_at, request.id;

-- name: StampDecisionCancelMessageRequests :exec
UPDATE chat_message SET decision_request_ids = sqlc.arg('request_ids')::uuid[]
WHERE id = sqlc.arg('id') AND chat_session_id = sqlc.arg('chat_session_id');

-- name: GetDecisionCancelMessageForRequest :one
SELECT * FROM chat_message
WHERE chat_session_id = sqlc.arg('chat_session_id')
    AND sqlc.arg('request_id')::uuid = ANY(decision_request_ids)
    AND message_kind = 'decision_cancel_notice'
ORDER BY created_at DESC, id DESC LIMIT 1;

-- name: ListCoveredCardSummaries :many
-- What a batch card's answer also decides, in the order the batch card lists it.
SELECT request.id, request.issue_id, COALESCE(workspace.issue_prefix, 'MUL')::text AS issue_prefix, issue.number AS issue_number,
    issue.title AS issue_title, COALESCE(request.ask_json->>'decision', request.ask)::text AS decision, request.options
FROM decision_request request
JOIN issue ON issue.id = request.issue_id AND issue.workspace_id = request.workspace_id
JOIN workspace ON workspace.id = request.workspace_id
WHERE request.workspace_id = @workspace_id AND request.id = ANY(@ids::uuid[])
ORDER BY array_position(@ids::uuid[], request.id);
