-- CHE-11539: bounded workspace readback by time and reason.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_workflow_dispatch_decision_workspace_observed
    ON workflow_dispatch_decision (workspace_id, observed_at);
