SET LOCAL lock_timeout = '2s';

-- CHE-12428: the GitHub repository ID the connected GitHub App installation
-- reports for each workspace repository. The daemon broker reads it for
-- owner/repo slugs its local repo_ids does not name. slug is lower-case
-- owner/repo; one row per workspace repository, no foreign keys.
CREATE TABLE IF NOT EXISTS workspace_github_repo (
    workspace_id uuid NOT NULL,
    slug text NOT NULL,
    github_repo_id bigint NOT NULL CHECK (github_repo_id > 0),
    installation_id bigint NOT NULL,
    synced_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (workspace_id, slug)
);
