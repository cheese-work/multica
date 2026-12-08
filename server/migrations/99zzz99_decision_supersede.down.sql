SET LOCAL lock_timeout = '2s';

ALTER TABLE decision_request DROP CONSTRAINT IF EXISTS decision_request_superseded_provenance_check;

UPDATE decision_request
SET status = 'cancelled',
    cancel_reason = 'agent_withdrawn',
    withdraw_reason = CASE WHEN withdraw_reason = '' THEN superseded_reason ELSE withdraw_reason END,
    withdrawn_at = COALESCE(withdrawn_at, superseded_at, clock_timestamp()),
    cancel_notice_posted_at = COALESCE(cancel_notice_posted_at, superseded_at, clock_timestamp())
WHERE status = 'superseded';

ALTER TABLE decision_request DROP CONSTRAINT IF EXISTS decision_request_status_check;
ALTER TABLE decision_request ADD CONSTRAINT decision_request_status_check
    CHECK (status IN ('open', 'answered', 'disclaimed', 'cancelled'));

ALTER TABLE decision_request
    DROP COLUMN IF EXISTS superseded_by_decision_id,
    DROP COLUMN IF EXISTS superseded_by_answer_id,
    DROP COLUMN IF EXISTS superseded_reason,
    DROP COLUMN IF EXISTS superseded_at,
    DROP COLUMN IF EXISTS superseded_by_task_id,
    DROP COLUMN IF EXISTS superseded_by_user_id,
    DROP COLUMN IF EXISTS scope_key;
