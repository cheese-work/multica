CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_wakeup_receipt_started_dirty_mergeability
    ON issue_wakeup_receipt (wakeup_id, (payload->>'head_sha'))
    WHERE task_id IS NOT NULL
      AND event_type = 'pr.mergeability'
      AND (payload->>'merge_state') = 'DIRTY';
