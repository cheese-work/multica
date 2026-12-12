-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Serves the recovery-claim reaper's lookup of a task derived from a failed run
-- (q.rerun_of_task_id = failed_task_id); without it each lookup scans the table.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_rerun_of
    ON agent_task_queue (rerun_of_task_id)
    WHERE rerun_of_task_id IS NOT NULL;
