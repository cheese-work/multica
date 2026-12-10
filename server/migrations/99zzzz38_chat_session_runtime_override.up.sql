-- CHE-12133: per-session runtime override. chat_session.runtime_id is the
-- daemon's resume pointer (which runtime recorded p_chat_session); this column is
-- the user's choice of where the next turns run. NULL = the agent's runtime.
-- The matching index lives in the next migration (CONCURRENTLY, so the
-- ON DELETE SET NULL action of a runtime delete does not scan the table).
ALTER TABLE chat_session
    ADD COLUMN IF NOT EXISTS runtime_override_id UUID REFERENCES agent_runtime(id) ON DELETE SET NULL;

-- A chat task is bound to runtime `p_task_runtime`. It is authorised when that is
-- the agent's runtime (the 1:1 binding) or the runtime its chat session was
-- switched to. Claim fences use this instead of a bare a.runtime_id equality.
CREATE OR REPLACE FUNCTION chat_task_runtime_authorized(p_task_runtime uuid, p_agent_runtime uuid, p_chat_session uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT p_agent_runtime = p_task_runtime
        OR (p_chat_session IS NOT NULL AND p_task_runtime IS NOT NULL AND EXISTS (
            SELECT 1 FROM chat_session cs
            WHERE cs.id = p_chat_session AND cs.runtime_override_id = p_task_runtime))
$$;

-- The runtime a re-stamped chat task (retry, claim-failure requeue) keeps: its
-- own when the session still points there, else the agent's current one.
CREATE OR REPLACE FUNCTION chat_task_effective_runtime(p_agent_runtime uuid, p_task_runtime uuid, p_chat_session uuid)
RETURNS uuid LANGUAGE sql STABLE AS $$
    SELECT CASE WHEN p_chat_session IS NOT NULL AND p_task_runtime IS NOT NULL AND EXISTS (
        SELECT 1 FROM chat_session cs
        WHERE cs.id = p_chat_session AND cs.runtime_override_id = p_task_runtime)
    THEN p_task_runtime ELSE p_agent_runtime END
$$;
