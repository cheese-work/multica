CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_wakeup_receipt_dirty_mergeability_idx
    ON issue_wakeup_receipt (wakeup_id, (payload->>'head_sha'), (COALESCE(payload->>'base_sha', '')))
    INCLUDE (task_id)
    WHERE event_type = 'pr.mergeability' AND payload->>'merge_state' = 'DIRTY' AND task_id IS NOT NULL;
