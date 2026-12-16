SET LOCAL lock_timeout = '2s';

CREATE TABLE IF NOT EXISTS load_smoothing_hourly_rollup (
    workspace_id               UUID        NOT NULL,
    hour_utc                   TIMESTAMPTZ NOT NULL,
    lab                        TEXT        NOT NULL,
    total_tokens               BIGINT      NOT NULL DEFAULT 0,
    non_cache_tokens           BIGINT      NOT NULL DEFAULT 0,
    max_trailing_60m_total     BIGINT      NOT NULL DEFAULT 0,
    max_trailing_60m_non_cache BIGINT      NOT NULL DEFAULT 0,
    would_defer                BIGINT      NOT NULL DEFAULT 0,
    deferred                   BIGINT      NOT NULL DEFAULT 0,
    would_fill                 BIGINT      NOT NULL DEFAULT 0,
    in_band                    BIGINT      NOT NULL DEFAULT 0,
    protected_bypass           BIGINT      NOT NULL DEFAULT 0,
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, hour_utc, lab)
);
