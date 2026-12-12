SET LOCAL lock_timeout = '2s';

-- Keep the new table and mirror on rollback: old binaries continue to write
-- the legacy table, and a later upgrade still sees those writes. Removing the
-- table is a separate contract migration after the rollback window closes.
SELECT 1;
