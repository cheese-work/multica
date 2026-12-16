SET LOCAL lock_timeout = '2s';

ALTER TABLE run_capability_grant DROP COLUMN IF EXISTS workflows_token_claimed_at;
