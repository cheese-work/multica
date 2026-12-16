SET LOCAL lock_timeout = '2s';

ALTER TABLE run_capability_grant
    DROP CONSTRAINT IF EXISTS run_capability_grant_pinned_entries_shape,
    DROP COLUMN IF EXISTS pinned_entries;
