-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Composite index supporting stage_queue_waiting NOT EXISTS anti-joins by
-- (issue_id, agent_id, created_at DESC) without per-issue heap fetches.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_issue_agent_created_at
    ON agent_task_queue (issue_id, agent_id, created_at DESC)
    WHERE issue_id IS NOT NULL;
