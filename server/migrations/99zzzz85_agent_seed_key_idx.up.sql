-- One seeded role agent per seed_key in a workspace (CHE-12242). NULL seed keys are not indexed.
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_workspace_seed_key
    ON agent (workspace_id, seed_key)
    WHERE seed_key IS NOT NULL;
