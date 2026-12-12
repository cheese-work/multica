SET LOCAL lock_timeout = '2s';

-- CHE-11685: give ciwatch its own storage. The old System1 table remains
-- readable and writable during the rolling deployment and rollback window.
-- There is deliberately no foreign key: workspace deletion already owns the
-- ordering and the CI write path takes a KEY SHARE lock first.
CREATE TABLE IF NOT EXISTS ci_event (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL,
    subject_id uuid NOT NULL,
    class text NOT NULL,
    decision_source text,
    inputs jsonb NOT NULL DEFAULT '{}',
    predicted_key text,
    predicted_confidence real,
    predicted_precedents integer,
    predicted_at timestamptz,
    choice_key text,
    outcome_label text,
    time_to_green_ms bigint,
    labeled_at timestamptz,
    reversed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (workspace_id, subject_id)
);

CREATE INDEX IF NOT EXISTS ci_event_workspace_created_idx
    ON ci_event (workspace_id, created_at DESC);

-- Mirror old binaries' writes and labels during the compatibility window.
-- Creating the trigger locks the legacy table until this migration commits,
-- so no old writer can land between trigger installation and the backfill.
CREATE OR REPLACE FUNCTION ci_event_mirror_legacy() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.kind = 'ci_event' THEN
            DELETE FROM ci_event WHERE workspace_id = OLD.workspace_id AND subject_id = OLD.subject_id;
        END IF;
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.kind = 'ci_event' AND NEW.kind <> 'ci_event' THEN
        DELETE FROM ci_event WHERE workspace_id = OLD.workspace_id AND subject_id = OLD.subject_id;
    END IF;
    IF NEW.kind = 'ci_event' THEN
        INSERT INTO ci_event (id, workspace_id, subject_id, class, decision_source, inputs,
            predicted_key, predicted_confidence, predicted_precedents, predicted_at,
            choice_key, outcome_label, time_to_green_ms, labeled_at, reversed_at, created_at)
        VALUES (NEW.id, NEW.workspace_id, NEW.subject_id, NEW.class, NEW.decision_source, NEW.inputs,
            NEW.predicted_key, NEW.predicted_confidence, NEW.predicted_precedents, NEW.predicted_at,
            NEW.choice_key, NEW.outcome_label, NEW.time_to_green_ms, NEW.labeled_at, NEW.reversed_at, NEW.created_at)
        ON CONFLICT (workspace_id, subject_id) DO UPDATE SET
            class = EXCLUDED.class, decision_source = EXCLUDED.decision_source, inputs = EXCLUDED.inputs,
            predicted_key = EXCLUDED.predicted_key, predicted_confidence = EXCLUDED.predicted_confidence,
            predicted_precedents = EXCLUDED.predicted_precedents, predicted_at = EXCLUDED.predicted_at,
            choice_key = EXCLUDED.choice_key, outcome_label = EXCLUDED.outcome_label,
            time_to_green_ms = EXCLUDED.time_to_green_ms, labeled_at = EXCLUDED.labeled_at,
            reversed_at = EXCLUDED.reversed_at, created_at = EXCLUDED.created_at;
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS ci_event_mirror_legacy ON system1_observation;
CREATE TRIGGER ci_event_mirror_legacy AFTER INSERT OR UPDATE OR DELETE ON system1_observation
    FOR EACH ROW EXECUTE FUNCTION ci_event_mirror_legacy();

INSERT INTO ci_event (id, workspace_id, subject_id, class, decision_source, inputs,
    predicted_key, predicted_confidence, predicted_precedents, predicted_at,
    choice_key, outcome_label, time_to_green_ms, labeled_at, reversed_at, created_at)
SELECT id, workspace_id, subject_id, class, decision_source, inputs,
    predicted_key, predicted_confidence, predicted_precedents, predicted_at,
    choice_key, outcome_label, time_to_green_ms, labeled_at, reversed_at, created_at
FROM system1_observation
WHERE kind = 'ci_event'
ON CONFLICT (workspace_id, subject_id) DO NOTHING;
