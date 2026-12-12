-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Serves the recovery-claim reaper's lookup of a task derived from a failed run
-- (q.retry_of_task_id = failed_task_id); without it each lookup scans the table.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_retry_of
    ON agent_task_queue (retry_of_task_id)
    WHERE retry_of_task_id IS NOT NULL;
