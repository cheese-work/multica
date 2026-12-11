-- name: GetAgentRuntimeRecoveryBaseline :one
-- The built-in runtime row as it stood before a registration rewrites it.
SELECT id, status, last_seen_at, metadata
FROM agent_runtime
WHERE workspace_id = @workspace_id AND daemon_id = @daemon_id AND provider = @provider AND profile_id IS NULL;

-- name: ListRuntimeRecoveryWakeCandidates :many
-- Blocked issues stranded on a recovered runtime: the latest run ran there, or
-- the assignee is bound to it and a linked open PR has failing checks. Held,
-- parked, decision-waiting, dependency-blocked, running and already-woken
-- issues are left out (fail closed).
SELECT i.id
FROM issue i
WHERE i.workspace_id = @workspace_id
  AND i.status = 'blocked'
  AND i.assignee_type = 'agent'
  AND i.assignee_id IS NOT NULL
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
        SELECT 1 FROM runtime_recovery_wake w WHERE w.issue_id = i.id
          AND w.runtime_id = @runtime_id AND w.transition_key = @transition_key)
  AND (
        (SELECT t.runtime_id FROM agent_task_queue t
          WHERE t.issue_id = i.id AND t.status IN ('completed', 'failed', 'cancelled')
          ORDER BY COALESCE(t.completed_at, t.created_at) DESC, t.id DESC LIMIT 1) = @runtime_id
     OR (EXISTS (SELECT 1 FROM agent a WHERE a.id = i.assignee_id AND a.runtime_id = @runtime_id)
         AND EXISTS (
            SELECT 1 FROM issue_pull_request ip JOIN github_pull_request pr ON pr.id = ip.pull_request_id
            WHERE ip.issue_id = i.id AND pr.state IN ('open', 'draft') AND pr.checks_rollup_state = 'FAILURE'))
  )
ORDER BY i.updated_at ASC, i.id ASC
LIMIT @page_limit;

-- name: ClaimRuntimeRecoveryWake :one
-- Returns pgx.ErrNoRows when this (issue, runtime, transition) already woke.
INSERT INTO runtime_recovery_wake (workspace_id, runtime_id, issue_id, transition_key)
VALUES (@workspace_id, @runtime_id, @issue_id, @transition_key)
ON CONFLICT (issue_id, runtime_id, transition_key) DO NOTHING
RETURNING id;

-- name: SetRuntimeRecoveryWakeTask :exec
UPDATE runtime_recovery_wake SET task_id = @task_id WHERE id = @id;
