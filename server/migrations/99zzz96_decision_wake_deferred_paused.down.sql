UPDATE decision_answer SET wake_outcome = NULL WHERE wake_outcome = 'deferred_project_paused';

ALTER TABLE decision_answer
    DROP CONSTRAINT decision_answer_wake_outcome_check,
    ADD CONSTRAINT decision_answer_wake_outcome_check CHECK (
        wake_outcome IN ('run_enqueued', 'merged_into_queued', 'planned_input', 'comment_member', 'comment_unassigned', 'skipped_ineligible')
    );
