SET LOCAL lock_timeout = '2s';

-- CHE-12421: record the last bounded recovery probe of a breaker, and how it
-- was verified ('probe' for the lightweight health probe, 'canary' for the
-- single-task canary), so operators can see what the breaker last did.
ALTER TABLE provider_breaker
    ADD COLUMN IF NOT EXISTS last_probe_at timestamptz,
    ADD COLUMN IF NOT EXISTS probe_mode text;
