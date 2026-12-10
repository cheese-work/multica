-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- CHE-12146: ListDecisionDeliveryRequests returns every member of an intent,
-- cancelled ones included, so the partial idx_decision_request_live_intent
-- (WHERE status <> 'cancelled') cannot serve it. Without this index the generic
-- plan scans the workspace's decision_request rows.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_decision_request_intent
    ON decision_request (decision_intent_id)
    WHERE decision_intent_id IS NOT NULL;
