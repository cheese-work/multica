ALTER TABLE provider_breaker
    DROP COLUMN IF EXISTS last_probe_at,
    DROP COLUMN IF EXISTS probe_mode;
