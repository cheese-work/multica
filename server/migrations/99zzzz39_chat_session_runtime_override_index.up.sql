-- Serves the ON DELETE SET NULL action of agent_runtime deletes (CHE-1539 R9-S1).
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_chat_session_runtime_override_id
    ON chat_session (runtime_override_id)
    WHERE runtime_override_id IS NOT NULL;
