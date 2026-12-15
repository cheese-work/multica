-- Reverse lookup for the pool: which agents list a runtime (CHE-12242).
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_runtime_pool_runtime
    ON agent_runtime_pool (runtime_id)
    WHERE removed_at IS NULL;
