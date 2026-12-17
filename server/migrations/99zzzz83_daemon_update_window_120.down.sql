-- Rows above the old cap cannot satisfy the old CHECKs: clamp them first.
UPDATE daemon_update_schedule SET window_minutes = 30 WHERE window_minutes > 30;
UPDATE daemon_update_cycle SET deadline_at = started_at + interval '30 minutes' WHERE deadline_at > started_at + interval '30 minutes';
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
    ADD CONSTRAINT daemon_update_schedule_window_minutes_check CHECK (window_minutes BETWEEN 10 AND 30);
ALTER TABLE daemon_update_cycle DROP CONSTRAINT IF EXISTS daemon_update_cycle_deadline_check;
ALTER TABLE daemon_update_cycle
    ADD CONSTRAINT daemon_update_cycle_deadline_check CHECK (deadline_at <= started_at + interval '30 minutes');
