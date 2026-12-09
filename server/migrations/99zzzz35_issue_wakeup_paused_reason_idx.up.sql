-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Partial index on guard-paused disabled wakeups for keyset resume sweeps
-- (weekly_run_guard and rate-paused rules) without scanning historical wakeups.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_wakeup_paused_reason
    ON issue_wakeup (paused_reason, updated_at, id)
    WHERE NOT enabled
      AND paused_reason IS NOT NULL;
