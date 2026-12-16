-- name: GetWorkflowFailoverDBTime :one
SELECT now()::timestamptz AS db_now;

-- CHE-11539 durable failover decisions. One row per committed handoff revision.

-- The row is written only when every identity it names exists in the workspace
-- at write time (the table has no foreign keys by repository policy): an
-- orphaned reference inserts nothing, and the caller's transaction rolls back.
-- name: InsertWorkflowDispatchDecision :one
INSERT INTO workflow_dispatch_decision (
    workspace_id, issue_id, handoff_revision, original_agent_id, selected_agent_id,
    selected_runtime_id, original_provider, selected_provider, step, reason,
    breaker_state, observed_at, config_digest, candidate_evidence
)
SELECT sqlc.arg(workspace_id)::uuid, sqlc.arg(issue_id)::uuid, sqlc.arg(handoff_revision)::bigint,
       sqlc.arg(original_agent_id)::uuid, sqlc.narg(selected_agent_id)::uuid,
       sqlc.narg(selected_runtime_id)::uuid, sqlc.arg(original_provider)::text, sqlc.narg(selected_provider)::text,
       sqlc.arg(step)::text, sqlc.arg(reason)::text, sqlc.arg(breaker_state)::text,
       sqlc.arg(observed_at)::timestamptz, sqlc.arg(config_digest)::text, sqlc.arg(candidate_evidence)::jsonb
WHERE EXISTS (SELECT 1 FROM issue i WHERE i.id = sqlc.arg(issue_id)::uuid AND i.workspace_id = sqlc.arg(workspace_id)::uuid)
  AND EXISTS (SELECT 1 FROM agent a WHERE a.id = sqlc.arg(original_agent_id)::uuid AND a.workspace_id = sqlc.arg(workspace_id)::uuid)
  AND (sqlc.narg(selected_agent_id)::uuid IS NULL
       OR EXISTS (SELECT 1 FROM agent a WHERE a.id = sqlc.narg(selected_agent_id)::uuid AND a.workspace_id = sqlc.arg(workspace_id)::uuid))
  AND (sqlc.narg(selected_runtime_id)::uuid IS NULL
       OR EXISTS (SELECT 1 FROM agent_runtime r WHERE r.id = sqlc.narg(selected_runtime_id)::uuid AND r.workspace_id = sqlc.arg(workspace_id)::uuid))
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

-- A changed selection snapshot committed without any other issue change (a
-- changed parked exhaustion) takes a new revision, so its decision is distinct
-- history beside the earlier one, never an overwrite.
-- name: BumpIssueRevisionForDecision :one
UPDATE issue SET revision = revision + 1
WHERE id = $1 AND workspace_id = $2
RETURNING revision;
