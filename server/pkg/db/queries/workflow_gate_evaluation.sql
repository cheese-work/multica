-- CHE-10255: entry-gate evaluation evidence. Rows are written after the write
-- transaction ends; see internal/handler/issue_workflow_gate_evaluation.go.

-- name: CreateWorkflowGateEvaluation :exec
INSERT INTO workflow_gate_evaluation (
    workspace_id, workflow_id, attempt_id, issue_id, from_status, to_status,
    snapshot_revision, locked_revision, gate, kind, mode, verdict, reason,
    plugin_invocation_id, write_outcome
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
);

-- A viewer who cannot see an issue's project does not see its rows.
-- name: ListWorkflowGateEvaluations :many
SELECT e.* FROM workflow_gate_evaluation e
LEFT JOIN issue i ON i.id = e.issue_id
WHERE e.workspace_id = $1
  AND e.workflow_id = $2
  AND e.created_at >= sqlc.arg(since)::timestamptz
  AND e.created_at < sqlc.arg(until)::timestamptz
  AND (sqlc.narg('hidden_project_ids')::uuid[] IS NULL OR NOT (COALESCE(i.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY(sqlc.narg('hidden_project_ids')::uuid[])))
ORDER BY e.created_at, e.id
LIMIT sqlc.arg(row_limit)::int;

-- name: DeleteExpiredWorkflowGateEvaluations :execrows
DELETE FROM workflow_gate_evaluation WHERE created_at < $1;

-- Committed moves into one of the given statuses that left no committed
-- evaluation row beside them, for the issues that follow the workflow: the
-- issue's own override, else its project's. A platform move (edge, CI, run
-- budget) is never gated and is not listed. The row is written after the move
-- commits, so the match window is a minute either side of the activity.
-- name: ListUngatedWorkflowMoves :many
SELECT a.issue_id, a.created_at, (a.details ->> 'from')::text AS from_status, (a.details ->> 'to')::text AS to_status
FROM activity_log a
JOIN issue i ON i.id = a.issue_id
WHERE a.workspace_id = $1
  AND a.action = 'status_changed'
  AND a.created_at >= sqlc.arg(since)::timestamptz
  AND a.created_at < sqlc.arg(until)::timestamptz
  AND a.details ->> 'to' = ANY(sqlc.arg(to_statuses)::text[])
  AND COALESCE(a.details #>> '{trigger,cause,by,type}', '') <> 'system'
  AND (sqlc.narg('hidden_project_ids')::uuid[] IS NULL OR NOT (COALESCE(i.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY(sqlc.narg('hidden_project_ids')::uuid[])))
  AND (
    i.workflow_id = sqlc.arg(workflow_id)::uuid
    OR (i.workflow_id IS NULL AND i.project_id IN (
        SELECT p.id FROM project p
        WHERE p.workspace_id = $1 AND p.workflow_id = sqlc.arg(workflow_id)::uuid))
  )
  AND NOT EXISTS (
    SELECT 1 FROM workflow_gate_evaluation e
    WHERE e.workspace_id = $1
      AND e.workflow_id = sqlc.arg(workflow_id)::uuid
      AND e.issue_id = a.issue_id
      AND e.to_status = a.details ->> 'to'
      AND e.write_outcome = 'committed'
      AND e.created_at BETWEEN a.created_at - interval '1 minute' AND a.created_at + interval '1 minute'
  )
ORDER BY a.created_at, a.id
LIMIT sqlc.arg(row_limit)::int;
