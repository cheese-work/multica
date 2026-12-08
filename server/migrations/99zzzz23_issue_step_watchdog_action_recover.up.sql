-- CHE-11667: expand issue_step_watchdog_action.action CHECK to allow canonical 'recover' claims
-- while preserving historical actions and issue_step_watchdog_action_occurrence_uidx.
ALTER TABLE issue_step_watchdog_action
    DROP CONSTRAINT IF EXISTS issue_step_watchdog_action_action_check;

ALTER TABLE issue_step_watchdog_action
    ADD CONSTRAINT issue_step_watchdog_action_action_check
    CHECK (action IN ('would_act', 'block_budget', 'redispatch', 'notify_only', 'notify', 'recover'));
