-- CHE-12697 (slice 2 of CHE-12606): the durable receipt of a CI rerun.
-- The broker writes `started` before it asks GitHub to rerun a failed run
-- (no receipt, no rerun), then closes the row as `completed`, `refused` or
-- `unknown`. One row per (repo, run, attempt): a run attempt is rerun once, by
-- one task, even when two tasks race for it.
CREATE TABLE ci_rerun_receipt (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
    issue_id uuid NOT NULL REFERENCES issue(id) ON DELETE CASCADE,
    -- The receipt outlives the task that wrote it; only that task may close it.
    task_id uuid REFERENCES agent_task_queue(id) ON DELETE SET NULL,
    repo text NOT NULL,
    pr integer NOT NULL CHECK (pr > 0),
    head_sha text NOT NULL,
    run_id bigint NOT NULL CHECK (run_id > 0),
    -- The attempt the rerun starts.
    attempt integer NOT NULL CHECK (attempt > 1),
    state text NOT NULL CHECK (state IN ('started', 'completed', 'refused', 'unknown')),
    outcome text NOT NULL DEFAULT '' CHECK (outcome IN ('', 'rerun', 'refused', 'unknown')),
    reason text NOT NULL DEFAULT '',
    started_at timestamptz NOT NULL DEFAULT now(),
    closed_at timestamptz,
    CONSTRAINT ci_rerun_receipt_closed_chk CHECK ((state = 'started') = (closed_at IS NULL))
);

CREATE UNIQUE INDEX ci_rerun_receipt_run_attempt_uidx
    ON ci_rerun_receipt (workspace_id, repo, run_id, attempt);

CREATE INDEX ci_rerun_receipt_issue_idx
    ON ci_rerun_receipt (issue_id, started_at DESC);
