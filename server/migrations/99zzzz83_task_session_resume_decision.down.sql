ALTER TABLE agent_task_queue
    DROP COLUMN IF EXISTS session_resume_reason,
    DROP COLUMN IF EXISTS session_resume_step_changed;
