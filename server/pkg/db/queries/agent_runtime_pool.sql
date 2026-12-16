-- name: ListAgentRuntimePool :many
-- Every pool row of one agent: active members by rank, then tombstones.
SELECT * FROM agent_runtime_pool
WHERE agent_id = $1
ORDER BY (removed_at IS NOT NULL), rank, runtime_id;

-- name: UpsertAgentRuntimePoolMember :exec
-- Adds a member or revives a tombstone at the given rank.
INSERT INTO agent_runtime_pool (agent_id, runtime_id, rank)
VALUES (@agent_id, @runtime_id, @rank)
ON CONFLICT (agent_id, runtime_id) DO UPDATE
SET rank = EXCLUDED.rank, removed_at = NULL, updated_at = now();

-- name: TombstoneAgentRuntimePoolMembersNotIn :exec
-- Marks every active member that is not in the kept list as removed. A row is
-- never deleted, so enrollment can tell an admin removal from a new runtime.
UPDATE agent_runtime_pool
SET removed_at = now(), updated_at = now()
WHERE agent_id = @agent_id
  AND removed_at IS NULL
  AND NOT (runtime_id = ANY(@kept_runtime_ids::uuid[]));

-- name: SetAgentPoolMode :one
UPDATE agent SET pool_mode = @pool_mode, updated_at = now()
WHERE id = @id
RETURNING *;

-- name: SetAgentRuntimeTags :one
UPDATE agent_runtime SET tags = @tags::text[], updated_at = now()
WHERE id = @id AND workspace_id = @workspace_id
RETURNING *;
