-- name: UpsertLoadSmoothingUsageRollup :exec
INSERT INTO load_smoothing_hourly_rollup (
    workspace_id,
    hour_utc,
    lab,
    total_tokens,
    non_cache_tokens,
    max_trailing_60m_total,
    max_trailing_60m_non_cache,
    updated_at
)
VALUES (
    @workspace_id,
    @hour_utc,
    @lab,
    @total_tokens,
    @non_cache_tokens,
    @max_trailing_60m_total,
    @max_trailing_60m_non_cache,
    now()
)
ON CONFLICT (workspace_id, hour_utc, lab) DO UPDATE SET
    total_tokens = load_smoothing_hourly_rollup.total_tokens + EXCLUDED.total_tokens,
    non_cache_tokens = load_smoothing_hourly_rollup.non_cache_tokens + EXCLUDED.non_cache_tokens,
    max_trailing_60m_total = GREATEST(load_smoothing_hourly_rollup.max_trailing_60m_total, EXCLUDED.max_trailing_60m_total),
    max_trailing_60m_non_cache = GREATEST(load_smoothing_hourly_rollup.max_trailing_60m_non_cache, EXCLUDED.max_trailing_60m_non_cache),
    updated_at = now();

-- name: UpsertLoadSmoothingDecisionRollup :exec
INSERT INTO load_smoothing_hourly_rollup (
    workspace_id,
    hour_utc,
    lab,
    max_trailing_60m_total,
    max_trailing_60m_non_cache,
    would_defer,
    deferred,
    would_fill,
    in_band,
    protected_bypass,
    updated_at
)
VALUES (
    @workspace_id,
    @hour_utc,
    @lab,
    @max_trailing_60m_total,
    @max_trailing_60m_non_cache,
    @would_defer,
    @deferred,
    @would_fill,
    @in_band,
    @protected_bypass,
    now()
)
ON CONFLICT (workspace_id, hour_utc, lab) DO UPDATE SET
    max_trailing_60m_total = GREATEST(load_smoothing_hourly_rollup.max_trailing_60m_total, EXCLUDED.max_trailing_60m_total),
    max_trailing_60m_non_cache = GREATEST(load_smoothing_hourly_rollup.max_trailing_60m_non_cache, EXCLUDED.max_trailing_60m_non_cache),
    would_defer = load_smoothing_hourly_rollup.would_defer + EXCLUDED.would_defer,
    deferred = load_smoothing_hourly_rollup.deferred + EXCLUDED.deferred,
    would_fill = load_smoothing_hourly_rollup.would_fill + EXCLUDED.would_fill,
    in_band = load_smoothing_hourly_rollup.in_band + EXCLUDED.in_band,
    protected_bypass = load_smoothing_hourly_rollup.protected_bypass + EXCLUDED.protected_bypass,
    updated_at = now();

-- name: ListLoadSmoothingRollups :many
SELECT
    workspace_id,
    hour_utc,
    lab,
    total_tokens,
    non_cache_tokens,
    max_trailing_60m_total,
    max_trailing_60m_non_cache,
    would_defer,
    deferred,
    would_fill,
    in_band,
    protected_bypass,
    updated_at
FROM load_smoothing_hourly_rollup
WHERE workspace_id = @workspace_id
  AND hour_utc >= @since
ORDER BY hour_utc DESC, lab ASC;
