-- Shared runtime fence (CHE-12241). Legacy branch only: the agent's primary
-- runtime is the runtime. Replaces the inline agent.runtime_id = task.runtime_id
-- predicates at every claim, recovery and deferred-promotion site. No behaviour change.
CREATE OR REPLACE FUNCTION agent_may_run_on(p_task_id uuid, p_runtime_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM agent_task_queue t
        JOIN agent a ON a.id = t.agent_id
        WHERE t.id = p_task_id
          AND a.runtime_id = p_runtime_id
    );
$$;
