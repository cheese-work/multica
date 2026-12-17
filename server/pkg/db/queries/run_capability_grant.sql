-- name: CreateRunCapabilityGrant :one
INSERT INTO run_capability_grant (workspace_id, issue_id, scopes, granted_by_member_id, expires_at, reason, pinned_base_sha, pinned_head_sha)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.narg('pinned_base_sha'), sqlc.narg('pinned_head_sha'))
RETURNING *;

-- created_at and expires_at both come from now(), so a one-hour grant sits
-- exactly on the table's one-hour check whatever the clocks say.
-- name: CreateProtectedPathExceptionGrant :one
INSERT INTO run_capability_grant (workspace_id, issue_id, scopes, granted_by_member_id, created_at, expires_at, reason, pinned_head_sha, pinned_branch, pinned_paths, pinned_repo_id)
VALUES ($1, $2, $3, $4, now(), now() + make_interval(secs => sqlc.arg('ttl_seconds')::float8), $5, $6, $7, $8, $9)
RETURNING *;

-- name: ListProtectedPathExceptionGrantsForIssue :many
SELECT * FROM run_capability_grant
WHERE workspace_id = $1 AND issue_id = $2 AND pinned_branch IS NOT NULL
  AND (sqlc.arg('include_inactive')::bool OR (revoked_at IS NULL AND expires_at > clock_timestamp()))
ORDER BY created_at DESC, id
LIMIT 200;

-- name: ListActiveProtectedPathExceptionGrants :many
SELECT * FROM run_capability_grant
WHERE workspace_id = $1 AND pinned_branch IS NOT NULL AND revoked_at IS NULL AND expires_at > clock_timestamp()
ORDER BY created_at DESC, id
LIMIT 200;

-- The grants the push broker enforces for one run's issue: live, unrevoked and
-- naming the policy (scope protected_paths:<name>) it is checking.
-- name: ListLiveProtectedPathExceptionsForIssue :many
SELECT * FROM run_capability_grant
WHERE workspace_id = $1 AND issue_id = $2 AND pinned_branch IS NOT NULL
  AND revoked_at IS NULL AND expires_at > clock_timestamp()
  AND sqlc.arg('scope')::text = ANY(scopes)
ORDER BY created_at, id;

-- name: RevokeProtectedPathExceptionGrant :one
UPDATE run_capability_grant SET revoked_at = clock_timestamp()
WHERE id = $1 AND workspace_id = $2 AND issue_id = $3 AND pinned_branch IS NOT NULL AND revoked_at IS NULL
RETURNING *;

-- One live exception of one issue, by ID: the check behind a workflows:write
-- token (CHE-13226). Revoked and expired grants never match.
-- name: GetLiveProtectedPathExceptionForIssue :one
SELECT * FROM run_capability_grant
WHERE id = $1 AND workspace_id = $2 AND issue_id = $3 AND pinned_branch IS NOT NULL
  AND revoked_at IS NULL AND expires_at > clock_timestamp()
  AND sqlc.arg('scope')::text = ANY(scopes);

-- A workflows:write token for one exception takes three steps (CHE-13226).
-- Authorize records the push the server approved: only while the exception is
-- live, unused, and no other push holds it (a record older than five minutes
-- is stale and may be replaced).
-- name: ClaimProtectedPathWorkflowsToken :one
UPDATE run_capability_grant SET workflows_token_claimed_at = clock_timestamp(), workflows_token_push_sha256 = sqlc.arg('push_sha256')::text
WHERE id = $1 AND workspace_id = $2 AND issue_id = $3 AND pinned_branch IS NOT NULL
  AND revoked_at IS NULL AND expires_at > clock_timestamp()
  AND workflows_token_minted_at IS NULL
  AND (workflows_token_claimed_at IS NULL OR workflows_token_claimed_at < clock_timestamp() - interval '5 minutes')
  AND sqlc.arg('scope')::text = ANY(scopes)
RETURNING *;

-- Consume turns the approved push into the one token: it matches only the
-- recorded digest, once.
-- name: ConsumeProtectedPathWorkflowsToken :one
UPDATE run_capability_grant SET workflows_token_minted_at = clock_timestamp()
WHERE id = $1 AND workspace_id = $2 AND issue_id = $3 AND pinned_branch IS NOT NULL
  AND revoked_at IS NULL AND expires_at > clock_timestamp()
  AND workflows_token_minted_at IS NULL
  AND workflows_token_claimed_at > clock_timestamp() - interval '5 minutes'
  AND workflows_token_push_sha256 = sqlc.arg('push_sha256')::text
  AND sqlc.arg('scope')::text = ANY(scopes)
RETURNING *;

-- Gives the exception back when no token was minted.
-- name: ReleaseProtectedPathWorkflowsToken :exec
UPDATE run_capability_grant
SET workflows_token_claimed_at = NULL, workflows_token_push_sha256 = NULL, workflows_token_minted_at = NULL
WHERE id = $1 AND workspace_id = $2 AND pinned_branch IS NOT NULL;

-- The approved content of one exception (CHE-13227), written once by the push
-- broker that pushed the approved commit. A second write changes nothing: the
-- first record is the one a person's approval produced.
-- name: RecordProtectedPathExceptionPins :one
UPDATE run_capability_grant SET pinned_entries = sqlc.arg('entries')::jsonb
WHERE id = $1 AND workspace_id = $2 AND issue_id = $3 AND pinned_branch IS NOT NULL
  AND revoked_at IS NULL AND expires_at > clock_timestamp()
  AND pinned_entries IS NULL
  AND sqlc.arg('scope')::text = ANY(scopes)
RETURNING *;
