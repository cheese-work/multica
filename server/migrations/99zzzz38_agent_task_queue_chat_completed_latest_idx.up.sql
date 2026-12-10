-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- CHE-12146: ListLatestRunContextForChatSessions reads the latest completed run
-- of the current compaction epoch per DM. One leaf probe per requested session
-- instead of every historical task row of the session. The COALESCE key matches
-- the query's epoch comparison, so rows of earlier epochs are never walked.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_chat_completed_latest
    ON agent_task_queue (chat_session_id, (COALESCE(chat_compaction_epoch, 0)), completed_at DESC, id DESC)
    WHERE chat_session_id IS NOT NULL AND status = 'completed';
