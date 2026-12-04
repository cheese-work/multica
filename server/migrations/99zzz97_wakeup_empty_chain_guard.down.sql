DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM issue_wakeup WHERE paused_reason='empty_chain') THEN
        RAISE EXCEPTION 'Resolve empty-chain paused wakeups before rolling back this migration';
    END IF;
END $$;

ALTER TABLE issue_wakeup DROP CONSTRAINT IF EXISTS issue_wakeup_paused_reason_check;
ALTER TABLE issue_wakeup ADD CONSTRAINT issue_wakeup_paused_reason_check
    CHECK (paused_reason IN ('max_fires','loop','rate','run_budget','weekly_run_guard'));
