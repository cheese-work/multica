-- Focused recovery-ledger queries over retained issue_step_watchdog_action (CHE-11667).
-- Preserves historical action rows as immutable suppression evidence; no legacy notice replay.

-- name: GetLatestOrdinaryIssueStatusChange :one
-- Latest real status_changed activity on an issue, excluding recovery, legacy watchdog,
-- budget-watchdog, workflow remap, and same-status no-op entries.
SELECT id, details, actor_type, created_at
FROM activity_log
WHERE issue_id = @issue_id
  AND action = 'status_changed'
  AND COALESCE(details->>'from', '') IS DISTINCT FROM COALESCE(details->>'to', '')
  AND COALESCE(details->'trigger'->'cause'->>'kind', '') NOT IN (
    'idle_guard_recovery',
    'idle_guard_recovery_hold',
    'watchdog',
    'step_watchdog_budget',
    'workflow_remap'
  )
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListIssueStepWatchdogActionsForIssue :many
SELECT *
FROM issue_step_watchdog_action
WHERE issue_id = @issue_id
ORDER BY created_at ASC, id ASC;

-- name: ListIssueStepWatchdogActionsForUpdate :many
-- Serializes recovery claimers against historical suppression rows and prior recover claims.
SELECT *
FROM issue_step_watchdog_action
WHERE issue_id = @issue_id
ORDER BY created_at ASC, id ASC
FOR UPDATE;

-- name: GetLatestRecoverySourceTask :one
-- Most recent terminal non-cancelled-unstarted task on an issue, recorded as source evidence.
SELECT id, status, completed_at
FROM agent_task_queue
WHERE issue_id = @issue_id
  AND status IN ('completed', 'failed', 'cancelled')
  AND NOT (status = 'cancelled' AND dispatched_at IS NULL AND started_at IS NULL)
ORDER BY COALESCE(completed_at, created_at) DESC, id DESC
LIMIT 1;

-- name: ClaimStepWatchdogRecovery :one
-- Conflict-safe canonical claim insert on (issue_id, occurrence_key, 'recover').
-- Returns pgx.ErrNoRows when an existing recover row holds the occurrence slot.
INSERT INTO issue_step_watchdog_action (
    id, workspace_id, issue_id, occurrence_key, action, outcome, details
) VALUES (
    @id, @workspace_id, @issue_id, @occurrence_key, 'recover', @outcome, @details
)
ON CONFLICT (issue_id, occurrence_key, action) DO NOTHING
RETURNING *;

-- name: LockStepWatchdogRecoveryByOccurrence :one
SELECT *
FROM issue_step_watchdog_action
WHERE issue_id = @issue_id
  AND occurrence_key = @occurrence_key
  AND action = 'recover'
FOR UPDATE;

-- name: LockStepWatchdogRecoveryByID :one
SELECT *
FROM issue_step_watchdog_action
WHERE id = @id
  AND issue_id = @issue_id
  AND action = 'recover'
FOR UPDATE;

-- name: UpdateStepWatchdogRecovery :one
UPDATE issue_step_watchdog_action
SET outcome = @outcome,
    details = @details
WHERE id = @id
RETURNING *;

-- name: GetStepWatchdogRecoveryByIntentID :one
SELECT *
FROM issue_step_watchdog_action
WHERE issue_id = @issue_id
  AND action = 'recover'
  AND details->>'protocol' = 'idle_guard_recovery_v1'
  AND details->>'intent_id' = sqlc.arg('intent_id')::text
LIMIT 1;

-- name: ListMonitoredStepWatchdogRecoveries :many
-- Protocol-only active recovery rows (claimed or monitoring_task) backed by
-- issue_step_watchdog_action_recovery_monitor_idx. Keyset pagination avoids
-- scanning historical rows or notice debt.
SELECT *
FROM issue_step_watchdog_action
WHERE action = 'recover'
  AND details->>'protocol' = 'idle_guard_recovery_v1'
  AND outcome IN ('claimed', 'monitoring_task')
  AND (
    sqlc.narg('after_created_at')::timestamptz IS NULL
    OR (created_at, id) > (sqlc.narg('after_created_at')::timestamptz, sqlc.narg('after_id')::uuid)
  )
ORDER BY created_at ASC, id ASC
LIMIT @batch_size;

-- name: GetRecoveryContinuationState :one
-- Evaluates genuine live continuations, stops, and independent ordinary progress
-- on an issue while excluding recovery-owned tasks, output/fallback comments,
-- automatic transitions, and transport/notice descendants.
WITH RECURSIVE recovery_tasks(task_id) AS (
    SELECT t.id
    FROM agent_task_queue t
    LEFT JOIN issue_handoff_dispatch d ON d.id = t.handoff_dispatch_id
    WHERE t.issue_id = sqlc.arg('issue_id')::uuid
      AND (
        t.id = sqlc.narg('recovery_task_id')::uuid
        OR t.is_leader_task IS TRUE
        OR d.handoff_write = 'watchdog:recover'
      )
    UNION
    SELECT d.task_id
    FROM recovery_tasks rt
    JOIN issue_handoff_dispatch d
      ON d.issue_id = sqlc.arg('issue_id')::uuid
     AND d.source_task_id = rt.task_id
     AND d.task_id IS NOT NULL
)
SELECT
  EXISTS (
    SELECT 1 FROM agent_task_queue t
    WHERE t.issue_id = i.id
      AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory', 'deferred')
  )::boolean AS has_active_task,
  EXISTS (
    SELECT 1 FROM issue_wakeup w
    WHERE w.issue_id = i.id AND w.enabled AND w.paused_reason IS NULL
      AND (
        (w.system_rule IS NULL AND w.kind IN ('at', 'every', 'cron') AND w.next_fire_at IS NOT NULL)
        OR (w.system_rule IS NULL AND w.kind = 'event' AND w.condition IS NULL
            AND (
              (w.filter_actor_type IN ('agent', 'member')
                AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'task.%'))
              OR (w.filter_actor_type IS NULL
                AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'comment.%' AND e NOT LIKE 'task.%'))
              OR ((w.filter_actor_type IS NULL OR w.filter_actor_type = 'agent')
                AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e LIKE 'task.%')
                AND EXISTS (
                  SELECT 1 FROM agent_task_queue t
                  WHERE t.issue_id = i.id
                    AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory', 'deferred')
                    AND (w.filter_task_id IS NULL OR t.id = w.filter_task_id)
                ))
            ))
        OR (w.system_rule IS NULL AND w.condition ->> 'type' IN ('children_done', 'pull_request', 'github_run', 'other_issue'))
      )
  )::boolean AS has_live_wakeup,
  COALESCE(
    (SELECT c.author_type = 'agent' AND c.content LIKE '%mention://member/%'
     FROM comment c
     WHERE c.issue_id = i.id AND c.deleted_at IS NULL AND c.author_type <> 'system'
     ORDER BY c.created_at DESC, c.id DESC LIMIT 1),
    false
  )::boolean AS has_human_wait,
  EXISTS (
    SELECT 1 FROM issue child
    WHERE child.parent_issue_id = i.id AND child.status NOT IN ('done', 'cancelled')
      AND NOT EXISTS (
        SELECT 1 FROM issue_status s
        WHERE s.workspace_id = child.workspace_id AND s.key = child.status AND s.category IN ('done', 'closed'))
  )::boolean AS has_open_child,
  -- CHE-11669: same rule as ListCorrectedIdleStartedGuardIssues. PENDING and
  -- EXPECTED protect; in agent_review only a usable snapshot does, and a fresh
  -- red PR outranks a PENDING sibling.
  (
    EXISTS (
      SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
      WHERE ip.issue_id = i.id AND p.state IN ('open', 'draft')
        AND p.checks_rollup_state IN ('PENDING', 'EXPECTED')
        AND (
          i.status <> 'agent_review'
          OR (p.snapshot_head_sha <> '' AND p.snapshot_head_sha = p.head_sha
              AND p.snapshot_fetched_at IS NOT NULL
              AND p.snapshot_fetched_at >= clock_timestamp() - interval '30 minutes'
              AND (p.pr_updated_at IS NULL OR p.snapshot_fetched_at >= p.pr_updated_at)))
    )
    AND NOT (i.status = 'agent_review' AND EXISTS (
      SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
      WHERE ip.issue_id = i.id AND p.state IN ('open', 'draft')
        AND p.checks_rollup_state IN ('FAILURE', 'ERROR')
        AND p.snapshot_head_sha <> '' AND p.snapshot_head_sha = p.head_sha
        AND p.snapshot_fetched_at IS NOT NULL
        AND p.snapshot_fetched_at >= clock_timestamp() - interval '30 minutes'
        AND (p.pr_updated_at IS NULL OR p.snapshot_fetched_at >= p.pr_updated_at)))
  )::boolean AS has_pending_pr,
  EXISTS (
    SELECT 1 FROM decision_request r
    WHERE r.issue_id = i.id AND r.status = 'open' AND r.created_at > now() - interval '72 hours'
      AND NOT EXISTS (SELECT 1 FROM issue_decision_park d WHERE d.issue_id = i.id)
  )::boolean AS has_open_decision,
  EXISTS (
    SELECT 1 FROM project p
    WHERE p.id = i.project_id AND p.workspace_id = i.workspace_id
      AND p.status IN ('paused', 'cancelled', 'completed')
  )::boolean AS project_stopped,
  COALESCE(
    COALESCE(i.description, '') LIKE sqlc.arg('stop_prefix')::text
    OR COALESCE(i.metadata ->> 'delivery_stop', '') = 'stopped'
    OR COALESCE(i.metadata -> 'delivery_stop' ->> 'state', '') = 'stopped'
    OR EXISTS (
      SELECT 1 FROM issue p
      WHERE p.id = i.parent_issue_id
        AND (COALESCE(p.metadata ->> 'delivery_stop', '') = 'stopped'
             OR COALESCE(p.metadata -> 'delivery_stop' ->> 'state', '') = 'stopped')
    ),
    false
  )::boolean AS self_or_parent_stopped,
  NULLIF(GREATEST(
    COALESCE((
      SELECT max(c.created_at) FROM comment c
      WHERE c.issue_id = i.id
        AND c.deleted_at IS NULL
        AND c.author_type IN ('member', 'agent')
        AND c.created_at > sqlc.arg('after_ts')::timestamptz
        AND (c.source_task_id IS NULL OR c.source_task_id NOT IN (SELECT task_id FROM recovery_tasks))
        AND NOT (
          c.author_type = 'agent'
          AND c.source_task_id IS NULL
          AND sqlc.narg('recovery_agent_id')::uuid IS NOT NULL
          AND c.author_id = sqlc.narg('recovery_agent_id')::uuid
          AND sqlc.narg('recovery_task_started_at')::timestamptz IS NOT NULL
          AND c.created_at >= sqlc.narg('recovery_task_started_at')::timestamptz
          AND (sqlc.narg('recovery_task_completed_at')::timestamptz IS NULL OR c.created_at <= sqlc.narg('recovery_task_completed_at')::timestamptz)
        )
    ), '-infinity'::timestamptz),
    COALESCE((
      SELECT max(GREATEST(t.created_at, t.completed_at)) FROM agent_task_queue t
      WHERE t.issue_id = i.id
        AND t.id NOT IN (SELECT task_id FROM recovery_tasks)
        AND NOT (t.status = 'cancelled' AND t.dispatched_at IS NULL AND t.started_at IS NULL)
        AND COALESCE(t.completed_at, t.created_at) > sqlc.arg('after_ts')::timestamptz
    ), '-infinity'::timestamptz),
    COALESCE((
      SELECT max(a.created_at) FROM activity_log a
      WHERE a.issue_id = i.id
        AND a.actor_type IN ('member', 'agent')
        AND a.action <> 'workflow_role'
        AND a.created_at > sqlc.arg('after_ts')::timestamptz
        AND COALESCE(a.details->'trigger'->'cause'->>'kind', '') NOT IN (
          'idle_guard_recovery', 'idle_guard_recovery_hold', 'watchdog', 'step_watchdog_budget', 'workflow_remap', 'ci_advance'
        )
    ), '-infinity'::timestamptz)
  ), '-infinity'::timestamptz)::timestamptz AS last_ordinary_progress_at,
  (
    SELECT max(t.completed_at) FROM agent_task_queue t
    WHERE t.issue_id = i.id
      AND t.status IN ('completed', 'failed', 'cancelled')
      AND t.completed_at IS NOT NULL
      AND t.completed_at > sqlc.arg('after_ts')::timestamptz
      AND t.id NOT IN (SELECT task_id FROM recovery_tasks)
  )::timestamptz AS latest_non_recovery_task_ended_at
FROM issue i
WHERE i.id = sqlc.arg('issue_id')::uuid;
