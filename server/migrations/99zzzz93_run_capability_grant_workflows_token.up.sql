SET LOCAL lock_timeout = '2s';

-- CHE-13226: a protected-path exception may back one workflows:write push
-- token. The server claims the exception before it mints and releases the
-- claim if no token was minted, so one exception never backs two tokens.
ALTER TABLE run_capability_grant
    ADD COLUMN IF NOT EXISTS workflows_token_claimed_at timestamptz;
