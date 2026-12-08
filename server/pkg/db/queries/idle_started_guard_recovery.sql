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
