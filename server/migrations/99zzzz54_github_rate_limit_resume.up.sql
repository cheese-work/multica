SET LOCAL lock_timeout = '2s';

-- CHE-12263: one pending resume per issue. A run that hit a GitHub rate limit
-- records when the limit resets; the sweeper wakes the issue's agent at wake_at
-- (reset plus jitter) and settles the row with an outcome.
CREATE TABLE IF NOT EXISTS github_rate_limit_resume (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL,
    issue_id uuid NOT NULL,
    task_id uuid NOT NULL,
    reset_at timestamptz NOT NULL,
    wake_at timestamptz NOT NULL,
    outcome text,
    resume_task_id uuid,
    settled_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE UNIQUE INDEX IF NOT EXISTS github_rate_limit_resume_pending_idx
    ON github_rate_limit_resume (issue_id) WHERE settled_at IS NULL;
