-- WIP read model (CHE-13096, CHE-12905 PR 3): what the web renders of the
-- per-owner WIP cap. Reads only; the cap's own counts live in wip_cap.sql.

-- name: ListWIPHoldsByIssue :many
-- The hold a full cap put on each issue's oldest queued run. A hold is stamped
-- on the run (context.wip_hold) and cleared when the run is claimed; an issue
-- that has since started is not held, whatever its queued run still carries.
SELECT DISTINCT ON (atq.issue_id)
       atq.issue_id, atq.id AS task_id, atq.agent_id, atq.context -> 'wip_hold' AS hold
FROM agent_task_queue atq
JOIN issue i ON i.id = atq.issue_id
WHERE atq.issue_id = ANY(sqlc.arg('issue_ids')::uuid[])
  AND i.workspace_id = sqlc.arg('workspace_id')
  AND atq.status = 'queued'
  AND atq.context ? 'wip_hold'
  AND issue_wip_category(i.workspace_id, i.status) = 'unstarted'
ORDER BY atq.issue_id, atq.created_at, atq.id;

-- name: ListWIPParkedByIssue :many
-- The wip_parked activity row of each issue the stale-WIP sweep parked and
-- nobody has touched since: the issue holds no stamp, sits in an unstarted
-- category, and no person or agent moved it after the sweep. The sweep's own
-- status write is by 'system' and does not clear the mark; a restart stamps the
-- issue again, so the mark goes with it.
SELECT DISTINCT ON (a.issue_id)
       a.issue_id, a.id AS activity_id, a.created_at, a.details
FROM activity_log a
JOIN issue i ON i.id = a.issue_id
WHERE a.issue_id = ANY(sqlc.arg('issue_ids')::uuid[])
  AND i.workspace_id = sqlc.arg('workspace_id')
  AND a.action = 'wip_parked'
  AND i.wip_started_at IS NULL
  AND issue_wip_category(i.workspace_id, i.status) = 'unstarted'
  AND NOT EXISTS (
      SELECT 1 FROM activity_log s
      WHERE s.issue_id = a.issue_id
        AND s.action = 'status_changed'
        AND s.actor_type IN ('member', 'agent')
        AND s.created_at > a.created_at)
ORDER BY a.issue_id, a.created_at DESC, a.id DESC;

-- name: CountWIPInFlightByOwner :many
-- Started issues per owner, by the rules of CountWIPInFlight without reserved
-- runs: one query for every owner of the workspace, so a list of agents needs no
-- query per agent. An owner with no slot is absent.
SELECT wi.wip_owner_id AS owner_id, count(*)::bigint AS in_flight
FROM issue wi
WHERE wi.workspace_id = sqlc.arg('workspace_id')
  AND wi.wip_started_at IS NOT NULL
  AND wi.wip_owner_id IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM decision_request d
      WHERE d.issue_id = wi.id
        AND d.status = 'open'
        AND d.human_user_id IS NOT NULL
        AND d.created_at > now() - interval '72 hours')
  AND (NOT sqlc.arg('exclude_coordinators')::boolean OR NOT (
      EXISTS (
          SELECT 1 FROM issue c
          WHERE c.parent_issue_id = wi.id
            AND issue_wip_category(c.workspace_id, c.status) IN ('unstarted', 'started'))
      AND NOT EXISTS (
          SELECT 1 FROM agent_task_queue r
          WHERE r.issue_id = wi.id
            AND r.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory'))
  ))
GROUP BY wi.wip_owner_id;

-- name: ListWIPStampsByIssue :many
SELECT i.id, i.wip_started_at, i.wip_owner_id
FROM issue i
WHERE i.id = ANY(sqlc.arg('issue_ids')::uuid[])
  AND i.workspace_id = sqlc.arg('workspace_id');
