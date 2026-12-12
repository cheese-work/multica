-- Runtime pool of a role agent (CHE-12242, plan CHE-12193 step 3). An agent may
-- run on every active pool runtime; agent.runtime_id stays the primary runtime,
-- so every reader that ignores the pool keeps working. A removed member keeps
-- its row with removed_at set (a tombstone), so later enrollment does not add it
-- back. pool_mode is off for every existing agent. seed_key names a seeded role
-- agent (unique per workspace, NULL for user-made agents). tags are admin labels
-- on a runtime. No foreign keys: the API keeps the relations.
CREATE TABLE IF NOT EXISTS agent_runtime_pool (
    agent_id    UUID        NOT NULL,
    runtime_id  UUID        NOT NULL,
    rank        INTEGER     NOT NULL DEFAULT 0,
    removed_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (agent_id, runtime_id)
);

ALTER TABLE agent
    ADD COLUMN IF NOT EXISTS pool_mode BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS seed_key TEXT;

ALTER TABLE agent_runtime
    ADD COLUMN IF NOT EXISTS tags TEXT[] NOT NULL DEFAULT '{}';
