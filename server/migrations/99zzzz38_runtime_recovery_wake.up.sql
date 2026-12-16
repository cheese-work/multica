SET LOCAL lock_timeout = '2s';

-- One row per (issue, runtime, recovery transition): the claim that keeps a
-- repeated heartbeat or registration from waking the same blocked issue twice.
CREATE TABLE IF NOT EXISTS runtime_recovery_wake (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL,
    runtime_id uuid NOT NULL,
    issue_id uuid NOT NULL,
    transition_key text NOT NULL,
    task_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (issue_id, runtime_id, transition_key)
);
