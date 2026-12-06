CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_wakeup_receipt_checks_failed_head_sha_idx
    ON issue_wakeup_receipt (wakeup_id, (payload->>'head_sha'))
    WHERE event_type = 'pr.checks_failed';
