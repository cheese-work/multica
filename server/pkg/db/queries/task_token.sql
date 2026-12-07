-- name: CreateTaskToken :one
INSERT INTO task_token (token_hash, task_id, agent_id, workspace_id, user_id, expires_at, id)
VALUES ($1, $2, $3, $4, $5, $6, COALESCE(sqlc.narg('id')::uuid, gen_random_uuid()))
RETURNING *;

-- name: CreateGovernanceProposalTaskToken :one
INSERT INTO task_token (
    token_hash, task_id, agent_id, workspace_id, user_id, expires_at,
    purpose, governance_case_id, governance_attempt_id,
    governance_attempt_fence, governance_evidence_epoch
)
SELECT sqlc.arg('token_hash')::text, attempt.task_id, attempt.candidate_id,
       case_record.workspace_id, sqlc.arg('user_id')::uuid, sqlc.arg('expires_at')::timestamptz,
       'governance_proposal', case_record.id, attempt.id, attempt.attempt_fence,
       case_record.evidence_epoch
FROM governance_attempt AS attempt
JOIN governance_case AS case_record
  ON case_record.workspace_id = attempt.workspace_id
 AND case_record.id = attempt.case_id
JOIN governance_evaluation AS evaluation
  ON evaluation.workspace_id = case_record.workspace_id
 AND evaluation.case_id = case_record.id
 AND evaluation.attempt_id = attempt.id
JOIN governance_workspace_config AS control
  ON control.workspace_id = case_record.workspace_id
WHERE case_record.workspace_id = sqlc.arg('workspace_id')::uuid
  AND case_record.id = sqlc.arg('case_id')::uuid
  AND attempt.id = sqlc.arg('attempt_id')::uuid
  AND attempt.task_id = sqlc.arg('task_id')::uuid
  AND attempt.candidate_id = sqlc.arg('agent_id')::uuid
  AND attempt.kind = 'agent'
  AND attempt.redacted_at IS NULL
  AND attempt.terminal_at IS NULL
  AND attempt.deadline_at > now()
  AND case_record.current_attempt_id = attempt.id
  AND case_record.state = 'agent_attempt'
  AND case_record.control_epoch = control.control_epoch
  AND evaluation.redacted_at IS NULL
  AND control.settings->>'jev_governance_enabled' = 'true'
RETURNING *;

-- name: GetTaskTokenByHash :one
-- A token authenticates only while its task is live. Terminal task rows never
-- return to a live status (retries are new rows), so a token whose task is
-- completed, failed or cancelled is dead even when no path deleted it: the
-- bulk failure sweeps (runtime offline, stale tasks, daemon recovery) never
-- delete it, and the per-task deletes are best-effort (GitHub #11378).
-- originator_user_id, accountable_user_id and agent_owner_id are the other
-- people behind the run; authorization caps the token's authority at theirs.
SELECT tt.*, q.originator_user_id, q.accountable_user_id, a.owner_id AS agent_owner_id
FROM task_token tt
JOIN agent_task_queue q ON q.id = tt.task_id
JOIN agent a ON a.id = tt.agent_id
WHERE tt.token_hash = $1
  AND tt.expires_at > now()
  AND q.status NOT IN ('completed', 'failed', 'cancelled');

-- name: DeleteTaskTokensByTask :exec
DELETE FROM task_token WHERE task_id = $1;

-- name: DeleteExpiredTaskTokens :exec
DELETE FROM task_token WHERE expires_at <= now();
