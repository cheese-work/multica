-- Single statement: CREATE INDEX CONCURRENTLY cannot run inside a transaction.
-- Supports ListDecisionDeliveryRequests under both custom and generic plans
-- (BitmapOr with decision_request_id_uidx) without excluding cancelled rows,
-- avoiding sequential scans on decision_request.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_decision_request_human_intent
    ON decision_request (workspace_id, decision_intent_id, id)
    WHERE authority = 'human' AND decision_intent_id IS NOT NULL;
