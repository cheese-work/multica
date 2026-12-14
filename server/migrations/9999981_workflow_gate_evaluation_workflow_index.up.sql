CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_workflow_gate_evaluation_workflow_created
    ON workflow_gate_evaluation (workspace_id, workflow_id, created_at);
