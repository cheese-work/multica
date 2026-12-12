-- WIP cap (CHE-12093): workspace.settings.wip_cap bounds the issues that hold
-- an execution slot, and project.wip_limit bounds one project's. A todo run is
-- held when either cap is full. Claim-time admission and marking share these
-- counts; the claim SQL (ClaimAgentTask) is the only admission point.

-- name: LockWorkspaceWIPCap :exec
-- Serializes admission for one workspace. Held to commit.
SELECT pg_advisory_xact_lock(hashtextextended('wip-cap:' || sqlc.arg('workspace_id')::uuid::text, 0));

-- name: ListWIPCappedProjects :many
SELECT id, wip_limit FROM project
WHERE workspace_id = sqlc.arg('workspace_id')
  AND wip_limit > 0
  AND archived_at IS NULL;

-- name: CountWIPInFlight :one
-- Issues holding a slot: in_progress, or todo with a run already dispatched
-- (admitted, not yet moved to in_progress). With exclude_coordinators, a
-- passive coordinator does not count: it has an open child and no live run.
-- project_id (optional) narrows the count to one project's cap.
SELECT count(*)::bigint
FROM issue wi
WHERE wi.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('project_id')::uuid IS NULL OR wi.project_id = sqlc.narg('project_id')::uuid)
  AND (
      wi.status = 'in_progress'
      OR (wi.status = 'todo' AND EXISTS (
          SELECT 1 FROM agent_task_queue r
          WHERE r.issue_id = wi.id
            AND r.status IN ('dispatched', 'running', 'waiting_local_directory')))
  )
  AND (NOT sqlc.arg('exclude_coordinators')::boolean OR NOT (
      EXISTS (
          SELECT 1 FROM issue c
          WHERE c.parent_issue_id = wi.id
            AND c.status NOT IN ('done', 'cancelled')
            AND NOT EXISTS (
                SELECT 1 FROM issue_status s
                WHERE s.workspace_id = c.workspace_id AND s.key = c.status
                  AND s.category IN ('done', 'closed')))
      AND NOT EXISTS (
          SELECT 1 FROM agent_task_queue r
          WHERE r.issue_id = wi.id
            AND r.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory'))
  ));

-- name: MarkWIPHeldTasks :exec
-- Stamps the hold on an agent's queued todo-path runs that a full cap is
-- holding: the workspace cap (workspace_blocked) or a project cap (the run's
-- project is in blocked_project_ids). A run already stamped keeps its original
-- `since`. The limit and in_flight fields describe the workspace cap only.
UPDATE agent_task_queue atq
SET context = COALESCE(atq.context, '{}'::jsonb) || jsonb_build_object(
    'wip_hold', jsonb_build_object(
        'reason', 'wip_cap',
        'scope', CASE WHEN sqlc.arg('workspace_blocked')::boolean THEN 'workspace' ELSE 'project' END,
        'since', now())
    || CASE WHEN sqlc.arg('workspace_blocked')::boolean THEN jsonb_build_object(
        'limit', sqlc.arg('wip_limit')::int,
        'in_flight', sqlc.arg('in_flight')::bigint)
       ELSE '{}'::jsonb END)
WHERE atq.agent_id = sqlc.arg('agent_id')
  AND atq.runtime_id = sqlc.arg('runtime_id')
  AND atq.status = 'queued'
  AND NOT (COALESCE(atq.context, '{}'::jsonb) ? 'wip_hold')
  AND NOT (sqlc.arg('urgent_bypass')::boolean AND atq.priority >= 4)
  AND (sqlc.arg('workspace_blocked')::boolean OR EXISTS (
      SELECT 1 FROM issue pi
      WHERE pi.id = atq.issue_id
        AND pi.project_id = ANY(sqlc.arg('blocked_project_ids')::uuid[])))
  AND NOT EXISTS (SELECT 1 FROM effective_issue_blocker ub
      JOIN issue ui ON ui.id = ub.issue_id AND ui.workspace_id = ub.workspace_id
      WHERE ub.blocker_issue_id = atq.issue_id
        AND ui.status NOT IN ('done', 'cancelled')
        AND NOT EXISTS (SELECT 1 FROM issue_status s
            WHERE s.workspace_id = ui.workspace_id AND s.key = ui.status
              AND s.category IN ('done', 'closed')))
  AND EXISTS (SELECT 1 FROM issue ti WHERE ti.id = atq.issue_id AND ti.status = 'todo');

-- name: IssueUnblocksOpenWork :one
-- True when the issue is a blocker of at least one open issue. Such a todo run
-- is admitted at the WIP cap and audited (CHE-12093 review).
SELECT EXISTS (SELECT 1 FROM effective_issue_blocker ub
    JOIN issue ui ON ui.id = ub.issue_id AND ui.workspace_id = ub.workspace_id
    WHERE ub.blocker_issue_id = sqlc.arg('issue_id')
      AND ui.status NOT IN ('done', 'cancelled')
      AND NOT EXISTS (SELECT 1 FROM issue_status s
          WHERE s.workspace_id = ui.workspace_id AND s.key = ui.status
            AND s.category IN ('done', 'closed')))::boolean;

-- name: ClearWIPHold :exec
UPDATE agent_task_queue
SET context = context - 'wip_hold'
WHERE id = $1 AND context ? 'wip_hold';

-- name: ListWIPHeldTasks :many
-- Queued todo-path runs of the workspace that a cap is holding, in admission
-- order. Holds are not cleared here: the claim clears the hold of the run it
-- admits (ClearWIPHold), so an earlier held run keeps its place until it is
-- claimed.
SELECT atq.*
FROM agent_task_queue atq
JOIN issue i ON i.id = atq.issue_id
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND i.status = 'todo'
  AND atq.status = 'queued'
  AND atq.context ? 'wip_hold'
ORDER BY atq.priority DESC, atq.created_at ASC, atq.id ASC;
