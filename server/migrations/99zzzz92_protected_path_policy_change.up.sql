SET LOCAL lock_timeout = '2s';

-- A protected-path policy change that waits for a person's passkey (CHE-13172).
-- The CLI opens one, prints a link to Settings > Guards and polls it; the owner
-- signs it in the browser. A change ends in exactly one terminal status and
-- never writes the policy unless it ends as `applied`. No foreign keys (repo
-- rule): the handlers validate the workspace and the member.
CREATE TABLE IF NOT EXISTS protected_path_policy_change (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL,
    name text NOT NULL CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'),
    delete_policy boolean NOT NULL,
    patterns text[],
    base_sha256 text NOT NULL CHECK (length(base_sha256) = 64),
    after_sha256 text NOT NULL CHECK (length(after_sha256) = 64),
    status text NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'applied', 'cancelled', 'rejected', 'expired', 'stale')),
    requested_by_user_id uuid NOT NULL,
    resolved_by_user_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    resolved_at timestamptz,
    CONSTRAINT protected_path_policy_change_shape CHECK (
        (delete_policy AND patterns IS NULL)
        OR (NOT delete_policy AND cardinality(patterns) BETWEEN 1 AND 64)
    ),
    CONSTRAINT protected_path_policy_change_resolved CHECK ((status = 'pending') = (resolved_at IS NULL))
);

CREATE INDEX IF NOT EXISTS protected_path_policy_change_pending_idx
    ON protected_path_policy_change (workspace_id, created_at DESC) WHERE status = 'pending';
