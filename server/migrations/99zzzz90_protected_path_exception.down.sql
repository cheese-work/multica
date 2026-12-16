SET LOCAL lock_timeout = '2s';

ALTER TABLE run_capability_grant DROP CONSTRAINT IF EXISTS run_capability_grant_exception_shape;
ALTER TABLE run_capability_grant
    DROP COLUMN IF EXISTS pinned_repo_id,
    DROP COLUMN IF EXISTS pinned_paths,
    DROP COLUMN IF EXISTS pinned_branch;
