-- Serves the after-commit override clear on agent_runtime deletes.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_chat_session_runtime_override_id
    ON chat_session (runtime_override_id)
    WHERE runtime_override_id IS NOT NULL;
