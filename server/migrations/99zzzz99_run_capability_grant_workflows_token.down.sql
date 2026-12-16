SET LOCAL lock_timeout = '2s';

ALTER TABLE run_capability_grant
    DROP COLUMN IF EXISTS workflows_token_minted_at,
    DROP COLUMN IF EXISTS workflows_token_push_sha256,
    DROP COLUMN IF EXISTS workflows_token_claimed_at;
