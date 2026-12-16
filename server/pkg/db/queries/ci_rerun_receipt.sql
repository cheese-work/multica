-- CHE-12697: durable CI rerun receipts. The daemon broker opens a receipt
-- before it reruns a failed workflow run and closes it after.

-- name: OpenCIRerunReceipt :one
-- A run attempt is claimed once, by one task, ever. Any later open of the same
-- run attempt (another task, or the same task retrying, open or closed) gets no
-- row back, so the caller must not rerun.
INSERT INTO ci_rerun_receipt (workspace_id, issue_id, task_id, repo, pr, head_sha, run_id, attempt, state)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'started')
ON CONFLICT (workspace_id, repo, run_id, attempt) DO NOTHING
RETURNING *;

-- name: CloseCIRerunReceipt :one
-- Closes an open receipt of the same task once. No row back means there was no
-- open receipt to close: read it with GetCIRerunReceiptForTask to tell why.
UPDATE ci_rerun_receipt
SET state = sqlc.arg('state'), outcome = sqlc.arg('outcome'), reason = sqlc.arg('reason'), closed_at = now()
WHERE workspace_id = sqlc.arg('workspace_id') AND repo = sqlc.arg('repo')
  AND run_id = sqlc.arg('run_id') AND attempt = sqlc.arg('attempt')
  AND task_id = sqlc.arg('task_id') AND state = 'started'
RETURNING *;

-- name: GetCIRerunReceiptForTask :one
SELECT * FROM ci_rerun_receipt
WHERE workspace_id = $1 AND repo = $2 AND run_id = $3 AND attempt = $4 AND task_id = $5;

-- name: ListCIRerunReceiptsByIssue :many
SELECT * FROM ci_rerun_receipt
WHERE workspace_id = $1 AND issue_id = $2
ORDER BY started_at DESC, id
LIMIT 200;
