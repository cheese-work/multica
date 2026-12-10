-- name: InsertDecisionDelegation :one
INSERT INTO decision_delegation (id, workspace_id, issue_id, asking_agent_id, leader_agent_id, escalation_class, ask, fingerprint, comment_id, task_id)
VALUES (sqlc.arg('id'), sqlc.arg('workspace_id'), sqlc.arg('issue_id'), sqlc.arg('asking_agent_id'), sqlc.arg('leader_agent_id'), 'reversible', sqlc.arg('ask'), sqlc.arg('fingerprint'), sqlc.arg('comment_id'), sqlc.narg('task_id'))
ON CONFLICT (workspace_id, issue_id, fingerprint) DO NOTHING
RETURNING *;

-- name: GetDecisionDelegationByFingerprint :one
SELECT * FROM decision_delegation
WHERE workspace_id = sqlc.arg('workspace_id') AND issue_id = sqlc.arg('issue_id') AND fingerprint = sqlc.arg('fingerprint');

-- name: ListDecisionDelegations :many
SELECT delegation.id, delegation.issue_id, issue.number AS issue_number, delegation.asking_agent_id, asker.name AS asking_agent_name,
    delegation.leader_agent_id, leader.name AS leader_agent_name, delegation.escalation_class, delegation.ask, delegation.comment_id, delegation.created_at
FROM decision_delegation delegation
JOIN issue ON issue.id = delegation.issue_id AND issue.workspace_id = delegation.workspace_id
JOIN agent asker ON asker.id = delegation.asking_agent_id AND asker.workspace_id = delegation.workspace_id
JOIN agent leader ON leader.id = delegation.leader_agent_id AND leader.workspace_id = delegation.workspace_id
WHERE delegation.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('before_created_at')::timestamptz IS NULL OR (delegation.created_at, delegation.id) < (sqlc.narg('before_created_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY delegation.created_at DESC, delegation.id DESC
LIMIT sqlc.arg('page_size')::int;

-- name: CountRecentDecisionDelegations :one
-- Delegations of the last 7 days: what keeps the Decisions view reachable with no human card open.
SELECT count(*)::int AS recent FROM decision_delegation
WHERE workspace_id = sqlc.arg('workspace_id') AND created_at > clock_timestamp() - interval '7 days';
