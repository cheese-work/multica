-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Serves the recovery-claim reaper and the paced-cap count: both read only the
-- open claims (claimed, submitted, ambiguous) of one workspace, oldest first.
CREATE INDEX CONCURRENTLY IF NOT EXISTS recovery_claim_open_idx
    ON recovery_claim (workspace_id, claimed_at)
    WHERE state IN ('claimed', 'submitted', 'ambiguous');
