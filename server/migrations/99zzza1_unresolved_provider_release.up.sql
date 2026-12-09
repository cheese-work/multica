-- Keep the unresolved-provider canary gate durable without inventing a provider.
CREATE TABLE unresolved_provider_release (
    workspace_id uuid PRIMARY KEY REFERENCES workspace(id) ON DELETE CASCADE,
    canary_task_id uuid REFERENCES agent_task_queue(id) ON DELETE SET NULL,
    canary_cool_off_s integer NOT NULL DEFAULT 300,
    next_canary_at timestamptz,
    canary_starts timestamptz[] NOT NULL DEFAULT '{}',
    last_release_at timestamptz,
    version bigint NOT NULL DEFAULT 1
);
