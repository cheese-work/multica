-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- ListNextTurnPREvents reads only events still waiting for the fallback bridge.
-- Delivered and superseded events are most of the table, so this partial index
-- keeps the read on the pending rows instead of a full issue_pr_event scan.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_pr_event_next_turn_pending
    ON issue_pr_event (observed_at, id)
    WHERE status IN ('next_turn', 'notified', 'accepted');
