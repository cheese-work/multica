-- CHE-12167: shared predicates for the WIP cap entry gate and finish-first claim
-- ordering. Both are read by the claim queries, so they live in one place.

-- wip_gated_issue: true when a queued run of the issue is an entry into
-- in-progress work and so counts against the workspace WIP cap. That is every
-- run of a todo, blocked, need_decision or agent_review issue, and the first
-- run of the current in_progress entry (a direct start: the status was written
-- straight to in_progress). A later run of an in_progress issue continues work
-- that already holds its slot.
--
-- The entry is the issue's newest status_changed row, when it names the current status. A run
-- holds the slot of that entry when it was dispatched at or after the move, or
-- was still active (not completed) when the move happened, as when a todo run
-- admitted into a slot moves its own issue to in_progress. A run that finished
-- before the move holds nothing: blocked -> in_progress after an earlier run
-- is a new entry and is gated. Without a status row (issues from before the
-- activity log, direct SQL writes) any earlier dispatch counts, as before.
-- p_except_task_id is left out of the "has run" test, so the run just claimed
-- does not make its own issue a continuation.
CREATE OR REPLACE FUNCTION wip_gated_issue(p_issue_id uuid, p_except_task_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
AS $$
    SELECT COALESCE((
        SELECT i.status IN ('todo', 'blocked', 'need_decision', 'agent_review')
            OR (i.status = 'in_progress' AND NOT EXISTS (
                SELECT 1 FROM agent_task_queue p
                WHERE p.issue_id = i.id
                  AND p.first_dispatched_at IS NOT NULL
                  AND p.id IS DISTINCT FROM p_except_task_id
                  AND (entered.entered_at IS NULL
                       OR p.first_dispatched_at >= entered.entered_at
                       OR p.completed_at IS NULL
                       OR p.completed_at >= entered.entered_at)))
        FROM issue i
        LEFT JOIN LATERAL (
            SELECT CASE WHEN a.details->>'to' = i.status THEN a.created_at END AS entered_at FROM activity_log a
            WHERE a.issue_id = i.id AND a.action = 'status_changed'
            ORDER BY a.created_at DESC, a.id DESC LIMIT 1
        ) entered ON true
        WHERE i.id = p_issue_id
    ), false);
$$;

-- claim_finish_first_tier: claim order tier of a queued run. Higher is claimed
-- first, ahead of priority, workflow step and age. Always 0 unless the
-- workspace sets settings.finish_first.enabled = true:
--   3 urgent, human chat, or waiting longer than max_wait_minutes (never delayed)
--   2 warm: the same agent finished a run on this issue with a session inside
--     cache_ttl_minutes, so a resume still hits the provider prompt cache
--   1 started issue (not todo/backlog/blocked/closed): closer to done
--   0 fresh work
-- Defaults: cache_ttl_minutes 55 (CHE-11978 stale-session TTL), max_wait_minutes 120.
CREATE OR REPLACE FUNCTION claim_finish_first_tier(p_task_id uuid)
RETURNS integer
LANGUAGE sql
STABLE
AS $$
    SELECT COALESCE((
        SELECT CASE
            WHEN COALESCE(ws.settings #>> '{finish_first,enabled}', '') <> 'true' THEN 0
            WHEN t.priority >= 4
                OR t.chat_session_id IS NOT NULL
                OR lower(COALESCE(t.originator_source, '')) = 'direct_human'
                OR t.created_at <= now() - make_interval(mins => CASE
                    WHEN ws.settings #>> '{finish_first,max_wait_minutes}' ~ '^[0-9]{1,6}$'
                    THEN (ws.settings #>> '{finish_first,max_wait_minutes}')::int ELSE 120 END)
                THEN 3
            WHEN t.issue_id IS NOT NULL AND EXISTS (
                SELECT 1 FROM agent_task_queue p
                WHERE p.agent_id = t.agent_id
                  AND p.issue_id = t.issue_id
                  AND p.id <> t.id
                  AND p.session_id IS NOT NULL
                  AND p.status IN ('completed', 'failed')
                  AND COALESCE(p.completed_at, p.started_at) >= now() - make_interval(mins => CASE
                    WHEN ws.settings #>> '{finish_first,cache_ttl_minutes}' ~ '^[0-9]{1,6}$'
                    THEN (ws.settings #>> '{finish_first,cache_ttl_minutes}')::int ELSE 55 END))
                THEN 2
            WHEN i.id IS NOT NULL AND i.status NOT IN ('backlog', 'todo', 'blocked', 'done', 'cancelled')
                AND NOT EXISTS (SELECT 1 FROM issue_status s
                    WHERE s.workspace_id = i.workspace_id AND s.key = i.status
                      AND s.category IN ('done', 'closed'))
                THEN 1
            ELSE 0
        END
        FROM agent_task_queue t
        JOIN agent a ON a.id = t.agent_id
        JOIN workspace ws ON ws.id = a.workspace_id
        LEFT JOIN issue i ON i.id = t.issue_id
        WHERE t.id = p_task_id
    ), 0);
$$;
