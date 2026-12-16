-- name: CreateProtectedPathPolicyChange :one
INSERT INTO protected_path_policy_change (
    workspace_id, name, delete_policy, patterns, base_sha256, after_sha256, requested_by_user_id, expires_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => sqlc.arg(ttl_seconds)::float8))
RETURNING *;

-- name: GetProtectedPathPolicyChange :one
SELECT * FROM protected_path_policy_change WHERE workspace_id = $1 AND id = $2;

-- name: GetProtectedPathPolicyChangeForUpdate :one
SELECT * FROM protected_path_policy_change WHERE workspace_id = $1 AND id = $2 FOR UPDATE;

-- name: ListPendingProtectedPathPolicyChanges :many
SELECT * FROM protected_path_policy_change
WHERE workspace_id = $1 AND status = 'pending' AND expires_at > now()
ORDER BY created_at DESC
LIMIT 20;

-- name: ResolveProtectedPathPolicyChange :one
-- Ends a pending change once. A change that is not pending is left as it is, so
-- a second resolve returns no row.
UPDATE protected_path_policy_change
SET status = $3, resolved_at = now(), resolved_by_user_id = sqlc.narg(resolved_by_user_id)
WHERE workspace_id = $1 AND id = $2 AND status = 'pending'
RETURNING *;
