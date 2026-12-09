-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Partial index on enabled PR checks_finished issue wakeups so snapshot sweeps
-- drive from the watched wakeup set instead of scanning all enabled wakeups.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_wakeup_pr_checks_finished
    ON issue_wakeup (issue_id)
    WHERE enabled
      AND condition->>'type' = 'pull_request'
      AND condition->>'event' = 'checks_finished';
