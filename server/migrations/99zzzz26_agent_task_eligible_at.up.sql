SET LOCAL lock_timeout = '2s';

ALTER TABLE agent_task_queue
    ADD COLUMN IF NOT EXISTS eligible_at TIMESTAMPTZ;
