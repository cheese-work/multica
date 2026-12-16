-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Narrow partial index for ReleaseStopsAttestedByDaemon so daemon stop-attestation
-- heartbeats probe only unacknowledged gate-cancelled tasks of that runtime.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_unacked_stop_release
    ON agent_task_queue (runtime_id, dispatched_at)
    WHERE status = 'cancelled'
      AND failure_reason IN ('superseded_head', 'pr_merged', 'pr_closed')
      AND cancel_acked_at IS NULL
      AND stop_unconfirmed_at IS NULL
      AND dispatched_at IS NOT NULL;
