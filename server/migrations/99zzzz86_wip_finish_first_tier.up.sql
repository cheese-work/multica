-- CHE-12944 (CHE-12905 PR 2): Finish-First claim rank. One function computes the
-- rank of a queued run, so the claim, both candidate lists and the claim bound
-- order identically; a higher rank is claimed first. Off unless workspace.settings.wip_cap.finish_first is true;
-- then every run is tier 0 and the existing aged priority order applies.
--
--   3  urgent, human chat, or waited longer than max_wait_minutes (default 120)
--   2  warm session: the same agent finished a run of the issue that kept a
--      resumable session at most 55 minutes ago
--   1  a started issue carrying a WIP stamp; the oldest stamp goes first
--   0  fresh work
-- rank = tier * 1e10, minus the stamp's epoch seconds in tier 1, so one number
-- carries both keys and compares exactly (numeric).
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '120s';

CREATE OR REPLACE FUNCTION wip_finish_first_rank(p_task agent_task_queue)
RETURNS NUMERIC
LANGUAGE sql STABLE PARALLEL SAFE AS $function$
    WITH cfg AS (
        SELECT w.settings -> 'wip_cap' AS c
          FROM agent a JOIN workspace w ON w.id = a.workspace_id
         WHERE a.id = p_task.agent_id
    ), stamp AS (
        SELECT i.wip_started_at FROM issue i WHERE i.id = p_task.issue_id
    )
    SELECT CASE
        WHEN NOT COALESCE((SELECT c ->> 'finish_first' = 'true' FROM cfg), false) THEN 0::numeric
        WHEN p_task.priority >= 4
          OR p_task.chat_session_id IS NOT NULL
          OR lower(COALESCE(p_task.originator_source, '')) = 'direct_human'
          OR p_task.created_at < now() - make_interval(mins => COALESCE(
                CASE WHEN (SELECT c ->> 'max_wait_minutes' FROM cfg) ~ '^[0-9]{1,5}$'
                     THEN (SELECT c ->> 'max_wait_minutes' FROM cfg)::int END, 120)) THEN 3e10::numeric
        WHEN p_task.issue_id IS NOT NULL AND EXISTS (
                SELECT 1 FROM agent_task_queue prev
                 WHERE prev.issue_id = p_task.issue_id
                   AND prev.agent_id = p_task.agent_id
                   AND prev.status = 'completed'
                   AND prev.session_id IS NOT NULL
                   AND prev.completed_at > now() - interval '55 minutes') THEN 2e10::numeric
        WHEN (SELECT wip_started_at FROM stamp) IS NOT NULL
            THEN 1e10::numeric - extract(epoch FROM (SELECT wip_started_at FROM stamp))::numeric
        ELSE 0::numeric
    END
$function$;
