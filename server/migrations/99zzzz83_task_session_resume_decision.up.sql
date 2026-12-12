-- Per-run record of the issue-claim session-resume decision (bounded reason +
-- whether the workflow step changed since the prior run). Both NULL = not
-- recorded for the current claim generation (older runs, rerun and chat claims).
ALTER TABLE agent_task_queue
    ADD COLUMN IF NOT EXISTS session_resume_reason TEXT,
    ADD COLUMN IF NOT EXISTS session_resume_step_changed BOOLEAN;
