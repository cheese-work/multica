SET LOCAL lock_timeout = '2s';

-- One row per issue the liveness reconciler has re-run: how many times in a row
-- it re-ran the issue in the same status without the status changing, and when
-- it last did. The claim on last_reconciled_at keeps two server ticks from
-- starting the same issue twice.
CREATE TABLE IF NOT EXISTS liveness_reconcile (
    issue_id uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    status text NOT NULL,
    attempts integer NOT NULL DEFAULT 1,
    last_reconciled_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    task_id uuid
);
