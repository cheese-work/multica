-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Covers CountUnreadInboxByWorkspace (recipient-scoped across workspaces) and
-- CountUnreadInbox (workspace-scoped) over active unread rows only, staying
-- narrow so PostgreSQL selects it over idx_inbox_recipient.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_inbox_item_active_unread
    ON inbox_item (recipient_type, recipient_id, workspace_id, issue_id)
    WHERE archived = false AND read = false;
