-- CHE-11311: a 30-minute drain window (27 after the 3-minute start cutoff) is too
-- short for hosts whose coding runs last 30 to 60+ minutes, so the 03:00 update
-- ended no_window. Raise the cap to 120 minutes on both tables that carry it.
-- Drop whatever CHECK guards window_minutes, whatever Postgres named it.
DO $$
DECLARE c RECORD;
BEGIN
    FOR c IN SELECT conname FROM pg_constraint
             WHERE conrelid = 'daemon_update_schedule'::regclass AND contype = 'c'
               AND pg_get_constraintdef(oid) LIKE '%window_minutes%'
    LOOP
        EXECUTE format('ALTER TABLE daemon_update_schedule DROP CONSTRAINT %I', c.conname);
    END LOOP;
END $$;
ALTER TABLE daemon_update_schedule
    ADD CONSTRAINT daemon_update_schedule_window_minutes_check CHECK (window_minutes BETWEEN 10 AND 120);
ALTER TABLE daemon_update_cycle DROP CONSTRAINT IF EXISTS daemon_update_cycle_deadline_check;
ALTER TABLE daemon_update_cycle
    ADD CONSTRAINT daemon_update_cycle_deadline_check CHECK (deadline_at <= started_at + interval '120 minutes');
