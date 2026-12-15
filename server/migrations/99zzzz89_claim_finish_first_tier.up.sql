-- CHE-12167: finish-first claim order. The claim queries sort by this tier
-- first (higher is claimed first), ahead of priority, workflow step and age.
-- It is 0 for every run unless the workspace sets settings.finish_first.enabled
-- = true, so the order is unchanged by default:
--   3 urgent, human chat, or waiting longer than max_wait_minutes (never delayed)
--   2 warm: the same agent finished a run on this issue with a session inside
--     cache_ttl_minutes, so a resume still hits the provider prompt cache
--   1 started issue (WIP category started, not blocked): closer to done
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
            WHEN i.id IS NOT NULL AND i.status <> 'blocked'
                AND issue_wip_category(i.workspace_id, i.status) = 'started'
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
