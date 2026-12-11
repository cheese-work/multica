-- name: ListLivenessReconcilerWorkspaces :many
-- Workspaces whose liveness reconciler is not off. An absent setting is shadow:
-- candidates are logged and nothing is written.
SELECT id, settings FROM workspace
WHERE COALESCE(settings -> 'liveness_reconciler' ->> 'mode', 'shadow') IN ('shadow', 'active');

-- name: ListLivenessOrphans :many
-- Open issues in an agent-owned status that nothing will continue: no run in
-- flight, no live wakeup, no open decision request, no person to wait on
-- (checked by the caller), no unmet blocker, no stop marker, project not
-- paused. The clock is the newest of the last issue write, the last run and
-- the last reconcile, so a reconcile restarts the wait. Pages are keyset
-- ordered (orphaned_since, id): the caller passes the last row of the previous
-- page as the cursor so no candidate is starved behind the first page. issue_id
-- narrows the scan to one issue, to recheck it under its row lock.
SELECT i.id, i.status, i.assignee_id, i.updated_at,
       clock.orphaned_since::timestamptz AS orphaned_since
FROM issue i
CROSS JOIN LATERAL (
  SELECT GREATEST(
    i.updated_at,
    (SELECT max(GREATEST(t.created_at, t.completed_at)) FROM agent_task_queue t WHERE t.issue_id = i.id),
    (SELECT r.last_reconciled_at FROM liveness_reconcile r WHERE r.issue_id = i.id)
  ) AS orphaned_since
) clock
WHERE i.workspace_id = @workspace_id
  AND (sqlc.narg('issue_id')::uuid IS NULL OR i.id = sqlc.narg('issue_id')::uuid)
  AND (sqlc.narg('after_id')::uuid IS NULL
       OR (clock.orphaned_since, i.id) > (sqlc.narg('after_since')::timestamptz, sqlc.narg('after_id')::uuid))
  AND i.status = ANY (@statuses::text[])
  AND i.assignee_type = 'agent'
  AND i.assignee_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM agent a WHERE a.id = i.assignee_id AND a.workspace_id = i.workspace_id AND a.archived_at IS NULL)
  AND (i.project_id IS NULL OR NOT EXISTS (
        SELECT 1 FROM project p WHERE p.id = i.project_id AND p.status = 'paused'))
  AND ltrim(split_part(COALESCE(i.description, ''), E'\n', 1)) NOT LIKE @stop_prefix::text
  AND NOT EXISTS (
        SELECT 1 FROM issue par WHERE par.id = i.parent_issue_id
          AND (COALESCE(par.metadata->>'delivery_stop', '') = 'stopped'
               OR COALESCE(par.metadata->'delivery_stop'->>'state', '') = 'stopped'))
  AND COALESCE(i.metadata->>'delivery_stop', '') <> 'stopped'
  AND COALESCE(i.metadata->'delivery_stop'->>'state', '') <> 'stopped'
  AND NOT EXISTS (
        SELECT 1 FROM decision_request d WHERE d.issue_id = i.id AND d.status = 'open')
  AND NOT issue_has_open_blockers(i.workspace_id, i.id)
  AND NOT EXISTS (
        SELECT 1 FROM agent_task_queue t WHERE t.issue_id = i.id
          AND t.status IN ('queued', 'dispatched', 'running'))
  AND NOT EXISTS (
        SELECT 1 FROM issue_wakeup w WHERE w.issue_id = i.id
          AND w.enabled AND w.paused_reason IS NULL)
  AND clock.orphaned_since <= now() - make_interval(secs => @orphan_seconds::float8)
ORDER BY clock.orphaned_since ASC, i.id ASC
LIMIT @page_limit;

-- name: ClaimLivenessReconcile :one
-- Counts one reconcile of an issue. Both counts restart when the status changed
-- since the last reconcile or the last one is older than reset_seconds, so an
-- issue that moved on is not held for an old stall. Returns pgx.ErrNoRows when
-- another tick reconciled it within cooldown_seconds.
INSERT INTO liveness_reconcile (issue_id, workspace_id, status, attempts, last_reconciled_at)
VALUES (@issue_id, @workspace_id, @status, 1, clock_timestamp())
ON CONFLICT (issue_id) DO UPDATE SET
  attempts = CASE
    WHEN liveness_reconcile.status = EXCLUDED.status
     AND liveness_reconcile.last_reconciled_at > now() - make_interval(secs => @reset_seconds::float8)
    THEN liveness_reconcile.attempts + 1 ELSE 1 END,
  refusals = CASE
    WHEN liveness_reconcile.status = EXCLUDED.status
     AND liveness_reconcile.last_reconciled_at > now() - make_interval(secs => @reset_seconds::float8)
    THEN liveness_reconcile.refusals ELSE 0 END,
  last_refusal = CASE
    WHEN liveness_reconcile.status = EXCLUDED.status
     AND liveness_reconcile.last_reconciled_at > now() - make_interval(secs => @reset_seconds::float8)
    THEN liveness_reconcile.last_refusal ELSE NULL END,
  status = EXCLUDED.status,
  last_reconciled_at = clock_timestamp(),
  task_id = NULL
WHERE liveness_reconcile.last_reconciled_at < now() - make_interval(secs => @cooldown_seconds::float8)
RETURNING attempts, refusals, COALESCE(last_refusal, '')::text AS last_refusal;

-- name: RecordLivenessRefusal :one
-- Counts a reconcile whose run could not start (the claim rolled back with it).
-- Runs on its own, after the rollback, and restarts the wait so refusals are
-- spaced by the orphan window.
INSERT INTO liveness_reconcile (issue_id, workspace_id, status, attempts, refusals, last_refusal, last_reconciled_at)
VALUES (@issue_id, @workspace_id, @status, 0, 1, @reason, clock_timestamp())
ON CONFLICT (issue_id) DO UPDATE SET
  refusals = CASE
    WHEN liveness_reconcile.status = EXCLUDED.status
     AND liveness_reconcile.last_reconciled_at > now() - make_interval(secs => @reset_seconds::float8)
    THEN liveness_reconcile.refusals + 1 ELSE 1 END,
  attempts = CASE
    WHEN liveness_reconcile.status = EXCLUDED.status
     AND liveness_reconcile.last_reconciled_at > now() - make_interval(secs => @reset_seconds::float8)
    THEN liveness_reconcile.attempts ELSE 0 END,
  last_refusal = EXCLUDED.last_refusal,
  status = EXCLUDED.status,
  last_reconciled_at = clock_timestamp()
RETURNING refusals;

-- name: SetLivenessReconcileTask :exec
UPDATE liveness_reconcile SET task_id = @task_id WHERE issue_id = @issue_id;
