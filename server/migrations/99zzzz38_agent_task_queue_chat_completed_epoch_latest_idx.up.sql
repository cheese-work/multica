-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Covering index for ListLatestRunContextForChatSessions LATERAL probes by
-- (chat_session_id, COALESCE(chat_compaction_epoch, 0), completed_at DESC, id DESC)
-- so each requested session performs one index-leaf lookup instead of scanning
-- every historical task row across epochs.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_chat_completed_epoch_latest
    ON agent_task_queue (
        chat_session_id,
        COALESCE(chat_compaction_epoch, 0),
        completed_at DESC,
        id DESC
    )
    INCLUDE (context_tokens, context_window)
    WHERE chat_session_id IS NOT NULL AND status = 'completed';
