-- Started PR-event delivery probes receipts from their started task IDs.
CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_wakeup_receipt_pr_event_started_task_idx
    ON issue_wakeup_receipt (task_id, wakeup_id, (payload->>'event_id'))
    WHERE event_type = 'pr.event' AND task_id IS NOT NULL;
