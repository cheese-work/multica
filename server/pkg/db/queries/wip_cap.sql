-- WIP cap (CHE-12093, per-owner since CHE-12943): the issues an owner has
-- started (issue.wip_started_at, stamped by the issue_wip_stamp trigger) bound
-- how much new work the owner is admitted. Claim-time admission, the held-run
-- marks and the agent start gate share these counts.

-- name: LockWIPOwnerAdmission :exec
-- Serializes agent starts of one owner: two agents starting the owner's issues
-- at once cannot both take the last slot. Held to commit. It is an advisory
-- lock, not the agent row lock, because a status write already holds the issue
-- row and the agent row lock is taken before issue rows everywhere else
-- (MUL-9501); the claim path serializes on the agent row it already holds.
SELECT pg_advisory_xact_lock(hashtextextended('wip-owner:' || sqlc.arg('owner_id')::uuid::text, 0));

-- name: TryLockWIPProject :one
-- Serializes the admission of runs into one capped project across owners: two
-- owners on different runtimes cannot both count a free slot. A claim tries the
-- lock only for a capped project it has a queued start in, and never waits for
-- it: when another claim holds it, this claim leaves that project's runs queued
-- for the next poll and goes on with everything else, so no claim waits on a
-- lock and no two claims can deadlock on locks. Held to commit.
SELECT pg_try_advisory_xact_lock(hashtextextended('wip-project:' || sqlc.arg('project_id')::uuid::text, 0))::boolean;

-- name: ListWIPCappedProjects :many
-- The workspace's capped projects in id order. has_queued_start is true when the claiming agent has a queued run
-- of an unstarted issue of the project on this runtime: only then does the claim
-- lock and count the project.
SELECT p.id, p.wip_limit,
       EXISTS (
           SELECT 1 FROM agent_task_queue atq
           JOIN issue i ON i.id = atq.issue_id
           WHERE i.project_id = p.id
             AND atq.agent_id = sqlc.arg('agent_id')
             AND atq.runtime_id = sqlc.arg('runtime_id')
             AND atq.status = 'queued'
             AND issue_wip_category(i.workspace_id, i.status) = 'unstarted'
       )::boolean AS has_queued_start
FROM project p
WHERE p.workspace_id = sqlc.arg('workspace_id')
  AND p.wip_limit > 0
  AND p.archived_at IS NULL
ORDER BY p.id;

-- name: CountWIPInFlight :one
-- Issues holding a slot: started issues stamped with the owner (owner_id) or,
-- without owner_id, any owner. With include_reserved, an unstarted issue whose
-- run is already dispatched also counts (admitted, not yet started). A passive
-- coordinator (open child, no live run; exclude_coordinators) and an issue
-- waiting on an open human decision younger than 72 h do not count; blocked
-- issues do. project_id (optional) narrows the count to one project's cap.
SELECT count(*)::bigint
FROM issue wi
WHERE wi.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('project_id')::uuid IS NULL OR wi.project_id = sqlc.narg('project_id')::uuid)
  AND (
      (wi.wip_started_at IS NOT NULL
          AND (sqlc.narg('owner_id')::uuid IS NULL OR wi.wip_owner_id = sqlc.narg('owner_id')::uuid))
      OR (sqlc.arg('include_reserved')::boolean
          AND wi.wip_started_at IS NULL
          AND issue_wip_category(wi.workspace_id, wi.status) = 'unstarted'
          AND EXISTS (
              SELECT 1 FROM agent_task_queue r
              WHERE r.issue_id = wi.id
                AND r.status IN ('dispatched', 'running', 'waiting_local_directory')
                AND (sqlc.narg('owner_id')::uuid IS NULL OR r.agent_id = sqlc.narg('owner_id')::uuid)))
  )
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
  ));

-- name: MarkWIPHeldTasks :exec
-- Stamps the hold on an agent's queued runs of unstarted issues that a full cap
-- is holding: the owner's cap (owner_blocked) or a project cap (the run's
-- project is in blocked_project_ids). A run already stamped keeps its original
-- `since`. The limit and in_flight fields describe the owner cap only.
UPDATE agent_task_queue atq
SET context = COALESCE(atq.context, '{}'::jsonb) || jsonb_build_object(
    'wip_hold', jsonb_build_object(
        'reason', 'wip_cap',
        'scope', CASE WHEN sqlc.arg('owner_blocked')::boolean THEN 'owner' ELSE 'project' END,
        'since', now())
    || CASE WHEN sqlc.arg('owner_blocked')::boolean THEN jsonb_build_object(
        'limit', sqlc.arg('wip_limit')::int,
        'in_flight', sqlc.arg('in_flight')::bigint)
       ELSE '{}'::jsonb END)
WHERE atq.agent_id = sqlc.arg('agent_id')
  AND atq.runtime_id = sqlc.arg('runtime_id')
  AND atq.status = 'queued'
  AND NOT (COALESCE(atq.context, '{}'::jsonb) ? 'wip_hold')
  AND NOT (sqlc.arg('urgent_bypass')::boolean AND atq.priority >= 4)
  AND (sqlc.arg('owner_blocked')::boolean OR EXISTS (
      SELECT 1 FROM issue pi
      WHERE pi.id = atq.issue_id
        AND pi.project_id = ANY(sqlc.arg('blocked_project_ids')::uuid[])))
  AND NOT EXISTS (SELECT 1 FROM effective_issue_blocker ub
      JOIN issue ui ON ui.id = ub.issue_id AND ui.workspace_id = ub.workspace_id
      WHERE ub.blocker_issue_id = atq.issue_id
        AND ui.wip_owner_id = atq.agent_id
        AND ui.wip_started_at IS NOT NULL)
  AND EXISTS (SELECT 1 FROM issue ti WHERE ti.id = atq.issue_id
      AND issue_wip_category(ti.workspace_id, ti.status) = 'unstarted');

-- name: IssueUnblocksOwnerWIP :one
-- True when the issue is a blocker of at least one issue the owner has started.
-- Such a start is admitted at the WIP cap and audited.
SELECT EXISTS (SELECT 1 FROM effective_issue_blocker ub
    JOIN issue ui ON ui.id = ub.issue_id AND ui.workspace_id = ub.workspace_id
    WHERE ub.blocker_issue_id = sqlc.arg('issue_id')
      AND ui.wip_owner_id = sqlc.arg('owner_id')
      AND ui.wip_started_at IS NOT NULL)::boolean;

-- name: ClearWIPHold :exec
UPDATE agent_task_queue
SET context = context - 'wip_hold'
WHERE id = $1 AND context ? 'wip_hold';

-- name: ListWIPHeldTasks :many
-- Queued runs of unstarted issues of the workspace that a cap is holding, in
-- admission order. Holds are not cleared here: the claim clears the hold of the
-- run it admits (ClearWIPHold), so an earlier held run keeps its place until it
-- is claimed.
SELECT atq.*
FROM agent_task_queue atq
JOIN issue i ON i.id = atq.issue_id
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND issue_wip_category(i.workspace_id, i.status) = 'unstarted'
  AND atq.status = 'queued'
  AND atq.context ? 'wip_hold'
ORDER BY atq.priority DESC, atq.created_at ASC, atq.id ASC;
