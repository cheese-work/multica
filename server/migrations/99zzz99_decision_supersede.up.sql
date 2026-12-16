SET LOCAL lock_timeout = '2s';

-- CHE-11088: Support attested superseding of duplicate open decision cards from
-- an already-answered parent/umbrella decision card, plus scope_key for
-- parent-child duplicate refusal.
ALTER TABLE decision_request
    ADD COLUMN IF NOT EXISTS superseded_by_decision_id uuid,
    ADD COLUMN IF NOT EXISTS superseded_by_answer_id uuid,
    ADD COLUMN IF NOT EXISTS superseded_reason text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS superseded_at timestamptz,
    ADD COLUMN IF NOT EXISTS superseded_by_task_id uuid,
    ADD COLUMN IF NOT EXISTS superseded_by_user_id uuid,
    ADD COLUMN IF NOT EXISTS scope_key text NOT NULL DEFAULT '';

ALTER TABLE decision_request DROP CONSTRAINT IF EXISTS decision_request_status_check;
ALTER TABLE decision_request ADD CONSTRAINT decision_request_status_check
    CHECK (status IN ('open', 'answered', 'disclaimed', 'cancelled', 'superseded'));

ALTER TABLE decision_request DROP CONSTRAINT IF EXISTS decision_request_superseded_provenance_check;
ALTER TABLE decision_request ADD CONSTRAINT decision_request_superseded_provenance_check CHECK (
    (status <> 'superseded' AND superseded_by_decision_id IS NULL AND superseded_by_answer_id IS NULL AND superseded_at IS NULL)
    OR (status = 'superseded' AND superseded_by_decision_id IS NOT NULL AND superseded_by_answer_id IS NOT NULL AND superseded_at IS NOT NULL AND superseded_by_decision_id <> id)
);
