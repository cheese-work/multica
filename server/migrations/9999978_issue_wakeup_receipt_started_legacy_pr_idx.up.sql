CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_wakeup_receipt_started_legacy_pr
    ON issue_wakeup_receipt (wakeup_id, event_type, (payload->>'head_sha'))
    WHERE task_id IS NOT NULL AND event_type IN ('pr.checks_failed', 'pr.mergeability');
