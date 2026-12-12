SET LOCAL lock_timeout = '2s';

-- A process ask (a plain agent question of the reversible class) that the
-- server routed to the workspace's leader agent instead of a person (CHE-12195).
-- Application code validates the ids; there are no foreign keys. The unique key
-- makes a retry of the same ask in the same task find this row, not a second one.
CREATE TABLE IF NOT EXISTS decision_delegation (
    id uuid PRIMARY KEY,
    workspace_id uuid NOT NULL,
    issue_id uuid NOT NULL,
    asking_agent_id uuid NOT NULL,
    leader_agent_id uuid NOT NULL,
    escalation_class text NOT NULL CHECK (escalation_class = 'reversible'),
    ask text NOT NULL,
    fingerprint text NOT NULL,
    comment_id uuid NOT NULL,
    task_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (workspace_id, issue_id, fingerprint)
);
