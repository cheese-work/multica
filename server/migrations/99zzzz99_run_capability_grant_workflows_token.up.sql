SET LOCAL lock_timeout = '2s';

-- CHE-13226: a protected-path exception may back one workflows:write push
-- token. The server records a push it authorized (claimed_at plus a digest of
-- task, repository, branch, commit and workflow files), lets exactly one token
-- request that matches the digest consume it (minted_at), and clears the
-- record when no token results. One exception never backs two tokens.
ALTER TABLE run_capability_grant
    ADD COLUMN IF NOT EXISTS workflows_token_claimed_at timestamptz,
    ADD COLUMN IF NOT EXISTS workflows_token_push_sha256 text,
    ADD COLUMN IF NOT EXISTS workflows_token_minted_at timestamptz;
