SET LOCAL lock_timeout = '2s';

-- CHE-13227: the exact content a protected-path exception approved. The push
-- broker records, once, the (mode, blob OID) of each protected path the approved
-- commit changed, or an explicit deleted marker. A later push on the same
-- branch is covered for a path only when it matches that map. NULL means none
-- recorded: such a grant stays exact-commit only.
ALTER TABLE run_capability_grant
    ADD COLUMN IF NOT EXISTS pinned_entries jsonb;

ALTER TABLE run_capability_grant
    ADD CONSTRAINT run_capability_grant_pinned_entries_shape CHECK (
        pinned_entries IS NULL
        OR (pinned_branch IS NOT NULL AND jsonb_typeof(pinned_entries) = 'object')
    );
