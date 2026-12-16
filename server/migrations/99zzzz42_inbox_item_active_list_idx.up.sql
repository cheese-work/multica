-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Serves ListInboxItems ORDER BY GREATEST(COALESCE(updated_at, created_at), returned_at) DESC, id DESC
-- so the active list stops at row_limit instead of scanning and sorting every active row.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_inbox_item_active_list
    ON inbox_item (workspace_id, recipient_type, recipient_id, GREATEST(COALESCE(updated_at, created_at), returned_at) DESC, id DESC)
    WHERE archived = false;
