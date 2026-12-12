-- name: ListWorkspaceGitHubRepos :many
SELECT workspace_id, slug, github_repo_id, installation_id, synced_at
FROM workspace_github_repo
WHERE workspace_id = @workspace_id
ORDER BY slug;

-- name: UpsertWorkspaceGitHubRepo :exec
INSERT INTO workspace_github_repo (workspace_id, slug, github_repo_id, installation_id, synced_at)
VALUES (@workspace_id, @slug, @github_repo_id, @installation_id, clock_timestamp())
ON CONFLICT (workspace_id, slug) DO UPDATE
SET github_repo_id = EXCLUDED.github_repo_id,
    installation_id = EXCLUDED.installation_id,
    synced_at = EXCLUDED.synced_at;

-- name: DeleteWorkspaceGitHubReposNotIn :exec
-- Drops bindings for repositories no longer covered by any installation.
DELETE FROM workspace_github_repo
WHERE workspace_id = @workspace_id AND NOT (slug = ANY(@keep_slugs::text[]));

-- name: DeleteWorkspaceGitHubReposByInstallation :exec
-- Drops the bindings an installation supplied once it leaves the workspace.
DELETE FROM workspace_github_repo
WHERE workspace_id = @workspace_id AND installation_id = @installation_id;
