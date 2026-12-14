-- CHE-10255 (CHE-9779 step 5): evidence of every entry-gate verdict of a status
-- write into a step that names a plugin gate. One row per gate per attempt, so a
-- core gate and the plugin gate that is meant to replace it can be compared on
-- the same attempt. The row is written after the write transaction ends, so a
-- refused or rolled-back write leaves one too.
--
-- The column set is an allowlist. There is no request snapshot, header,
-- signature, token or comment text: reason is the gate's own answer, at most 500
-- characters.
--
-- Relationships are application-owned by repository policy: no foreign keys.
-- Rows age out after 30 days (the sweep lives with the plugin invocation sweep).
-- The index is built in the next migration (CONCURRENTLY).
CREATE TABLE workflow_gate_evaluation (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL,
    workflow_id UUID NOT NULL,
    attempt_id UUID NOT NULL,
    issue_id UUID NOT NULL,
    from_status TEXT NOT NULL,
    to_status TEXT NOT NULL,
    snapshot_revision BIGINT NOT NULL,
    locked_revision BIGINT NOT NULL,
    gate TEXT NOT NULL CHECK (char_length(gate) BETWEEN 1 AND 200),
    kind TEXT NOT NULL CHECK (kind IN ('core', 'plugin')),
    mode TEXT NOT NULL CHECK (mode IN ('warn', 'block')),
    verdict TEXT NOT NULL CHECK (verdict IN ('allow', 'deny', 'error', 'stale')),
    reason TEXT NOT NULL DEFAULT '' CHECK (char_length(reason) <= 500),
    plugin_invocation_id UUID,
    -- The status_changed activity row of the committed move this attempt made.
    -- NULL for an attempt that did not commit. It ties a move to its own rows,
    -- so a move with no row is a gap even when another move of the same issue
    -- into the same step has one.
    status_activity_id UUID,
    write_outcome TEXT NOT NULL CHECK (write_outcome IN ('committed', 'refused', 'stale', 'error')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
