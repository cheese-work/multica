-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Covers ListSnoozedInbox over active snoozed rows only, ordered by snoozed_until
-- so expired snoozes (snoozed_until <= now()) are skipped and GROUP BY issue_id
-- can run index-only without scanning all active inbox items.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_inbox_item_active_snoozed
    ON inbox_item (workspace_id, recipient_type, recipient_id, snoozed_until, issue_id)
    INCLUDE (snoozed_at, created_at)
    WHERE archived = false AND snoozed_until IS NOT NULL;
