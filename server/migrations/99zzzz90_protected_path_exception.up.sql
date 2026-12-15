SET LOCAL lock_timeout = '2s';

-- CHE-13084: a protected_paths grant can be a one-time exception for one exact
-- branch and commit: it names the paths it covers and lives at most one hour.
-- Such a grant (pinned_branch set) is read only by the push broker, never by the
-- run profile resolver, so it does not elevate the run.
ALTER TABLE run_capability_grant
    ADD COLUMN IF NOT EXISTS pinned_branch text,
    ADD COLUMN IF NOT EXISTS pinned_paths text[];

ALTER TABLE run_capability_grant
    ADD CONSTRAINT run_capability_grant_exception_shape CHECK (
        pinned_branch IS NULL AND pinned_paths IS NULL
        OR (
            length(pinned_branch) BETWEEN 1 AND 255
            AND cardinality(pinned_paths) BETWEEN 1 AND 16
            AND pinned_head_sha IS NOT NULL
            AND expires_at <= created_at + interval '1 hour'
        )
    );
