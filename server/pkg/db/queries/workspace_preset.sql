-- name: ListWorkspacePresets :many
SELECT * FROM workspace_preset
WHERE workspace_id = $1
ORDER BY name;

-- name: GetWorkspacePresetByName :one
SELECT * FROM workspace_preset
WHERE workspace_id = $1 AND name = $2;

-- name: GetWorkspacePresetByNameForUpdate :one
SELECT * FROM workspace_preset
WHERE workspace_id = $1 AND name = $2
FOR UPDATE;

-- name: CreateWorkspacePreset :one
INSERT INTO workspace_preset (workspace_id, name, label, targets, required_tags, is_default, user_edited, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- UpdateWorkspacePreset writes every editable column; the caller applies the
-- merge (omitted = unchanged) before calling. An API write marks the row
-- user_edited.
-- name: UpdateWorkspacePreset :one
UPDATE workspace_preset SET
    label = $3,
    targets = $4,
    required_tags = $5,
    is_default = $6,
    user_edited = true,
    updated_at = now()
WHERE workspace_id = $1 AND name = $2
RETURNING *;

-- name: ClearWorkspacePresetDefault :exec
UPDATE workspace_preset SET is_default = false, updated_at = now()
WHERE workspace_id = $1 AND is_default;

-- name: DeleteWorkspacePreset :execrows
DELETE FROM workspace_preset
WHERE workspace_id = $1 AND name = $2;

-- name: CountAgentPresetOverrides :many
-- How many agents carry an own preset of the same name as each workspace
-- preset. An agent preset wins over the workspace preset for that agent.
SELECT ap.name::text AS name, COUNT(DISTINCT ap.agent_id)::bigint AS agents
FROM agent_preset ap
WHERE ap.workspace_id = $1
  AND ap.name IN (SELECT w.name FROM workspace_preset w WHERE w.workspace_id = $1)
GROUP BY ap.name;
