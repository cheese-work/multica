-- name: GetWorkflowFailoverDBTime :one
SELECT now()::timestamptz AS db_now;

-- CHE-11539 durable failover decisions. One row per committed handoff revision.

-- name: InsertWorkflowDispatchDecision :one
INSERT INTO workflow_dispatch_decision (
    workspace_id, issue_id, handoff_revision, original_agent_id, selected_agent_id,
    selected_runtime_id, original_provider, selected_provider, step, reason,
    breaker_state, observed_at, config_digest, candidate_evidence
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, sqlc.narg('selected_provider'), $8, $9, $10, $11, $12, $13
)
RETURNING *;

-- name: GetWorkflowDispatchDecision :one
SELECT * FROM workflow_dispatch_decision WHERE id = $1 AND workspace_id = $2;

-- The decision of one committed handoff revision, only for the identity it
-- selected: a wrong revision or another agent never matches.
-- name: GetWorkflowDispatchDecisionForHandoff :one
SELECT * FROM workflow_dispatch_decision
WHERE issue_id = $1 AND handoff_revision = $2 AND selected_agent_id = $3;

-- name: GetWorkflowDispatchDecisionByRevision :one
SELECT * FROM workflow_dispatch_decision WHERE issue_id = $1 AND handoff_revision = $2;

-- Bounded, workspace-scoped readback for dashboards and retros.
-- name: ListWorkflowDispatchDecisions :many
SELECT * FROM workflow_dispatch_decision
WHERE workspace_id = $1
  AND observed_at >= sqlc.arg(since)::timestamptz
  AND observed_at < sqlc.arg(until)::timestamptz
  AND (sqlc.narg('reason')::text IS NULL OR reason = sqlc.narg('reason')::text)
ORDER BY observed_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: DeleteWorkflowDispatchDecisionsForIssue :exec
DELETE FROM workflow_dispatch_decision WHERE issue_id = $1 AND workspace_id = $2;

-- A changed selection snapshot committed without any other issue change (a
-- changed parked exhaustion) takes a new revision, so its decision is distinct
-- history beside the earlier one, never an overwrite.
-- name: BumpIssueRevisionForDecision :one
UPDATE issue SET revision = revision + 1
WHERE id = $1 AND workspace_id = $2
RETURNING revision;
