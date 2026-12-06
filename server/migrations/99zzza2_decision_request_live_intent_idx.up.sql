CREATE INDEX CONCURRENTLY IF NOT EXISTS decision_request_live_intent_idx
    ON decision_request (decision_intent_id)
    WHERE status <> 'cancelled';
