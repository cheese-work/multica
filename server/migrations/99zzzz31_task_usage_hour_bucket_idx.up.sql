-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Supports hourly usage rollup slice lookups by (UTC hour bucket, provider, model)
-- without scanning all historical agent_task_queue rows for each dirty agent.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_task_usage_hour_bucket_provider_model
    ON task_usage (task_usage_hour_bucket(created_at), provider, model);
