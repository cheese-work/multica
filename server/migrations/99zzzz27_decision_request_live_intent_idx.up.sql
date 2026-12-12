CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_decision_request_live_intent
    ON decision_request (decision_intent_id)
    WHERE status <> 'cancelled';
