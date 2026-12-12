-- WIP cap (CHE-12093): workspace.settings.wip_cap bounds the issues that hold
-- an execution slot. Claim-time admission and release share this count.

-- name: LockWorkspaceWIPCap :exec
-- Serializes admission and release for one workspace. Held to commit.
SELECT pg_advisory_xact_lock(hashtextextended('wip-cap:' || sqlc.arg('workspace_id')::uuid::text, 0));

-- name: CountWIPInFlight :one
-- Issues holding a slot: in_progress, or an entry-status issue (todo, blocked,
-- need_decision, agent_review) with a run already dispatched (admitted, not yet
-- moved to in_progress). An in_progress issue whose first run is still queued
-- is a direct start waiting for admission and holds no slot yet. With
-- exclude_coordinators, a passive coordinator does not count: it has an open
-- child and no live run.
SELECT count(*)::bigint
FROM issue wi
WHERE wi.workspace_id = sqlc.arg('workspace_id')
  AND (
      (wi.status = 'in_progress' AND NOT (
          wip_gated_issue(wi.id, NULL)
          AND EXISTS (SELECT 1 FROM agent_task_queue q
              WHERE q.issue_id = wi.id AND q.status = 'queued')))
      OR (wi.status IN ('todo', 'blocked', 'need_decision', 'agent_review') AND EXISTS (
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
-- Stamps the structured hold reason on an agent's queued entry-path runs that
-- the cap is holding. A run already stamped keeps its original `since`.
UPDATE agent_task_queue atq
SET context = COALESCE(atq.context, '{}'::jsonb) || jsonb_build_object('wip_hold', jsonb_build_object(
    'reason', 'wip_cap',
    'limit', sqlc.arg('wip_limit')::int,
    'in_flight', sqlc.arg('in_flight')::bigint,
    'since', now()))
WHERE atq.agent_id = sqlc.arg('agent_id')
  AND atq.runtime_id = sqlc.arg('runtime_id')
  AND atq.status = 'queued'
  AND NOT (COALESCE(atq.context, '{}'::jsonb) ? 'wip_hold')
  AND NOT (sqlc.arg('urgent_bypass')::boolean AND atq.priority >= 4)
  AND NOT EXISTS (SELECT 1 FROM effective_issue_blocker ub
      JOIN issue ui ON ui.id = ub.issue_id AND ui.workspace_id = ub.workspace_id
      WHERE ub.blocker_issue_id = atq.issue_id
        AND ui.status NOT IN ('done', 'cancelled')
        AND NOT EXISTS (SELECT 1 FROM issue_status s
            WHERE s.workspace_id = ui.workspace_id AND s.key = ui.status
              AND s.category IN ('done', 'closed')))
  AND wip_gated_issue(atq.issue_id, atq.id);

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

-- name: ReleaseWIPHeldTasks :many
-- Clears the hold of up to max_release runs of the workspace, highest priority
-- first, then oldest, so the next claim sees them as admissible.
WITH picked AS (
    SELECT atq.id
    FROM agent_task_queue atq
    JOIN agent a ON a.id = atq.agent_id
    WHERE a.workspace_id = sqlc.arg('workspace_id')
      AND atq.status = 'queued'
      AND atq.context ? 'wip_hold'
    ORDER BY atq.priority DESC, atq.created_at ASC, atq.id ASC
    LIMIT sqlc.arg('max_release')::int
    FOR UPDATE OF atq SKIP LOCKED
)
UPDATE agent_task_queue t
SET context = t.context - 'wip_hold'
FROM picked
WHERE t.id = picked.id
RETURNING t.*;

-- name: WIPGatedIssue :one
-- True when a run of the issue is an entry the cap gates (see wip_gated_issue).
-- except_task_id is the run just claimed: it does not count as earlier work.
SELECT wip_gated_issue(sqlc.arg('issue_id')::uuid, sqlc.arg('except_task_id')::uuid)::boolean;
