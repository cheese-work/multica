-- Persist server-estimated USD ticks, cost provenance basis, and terminal-finality
-- state on task_usage, and carry estimated ticks + incomplete-row counts into
-- task_usage_hourly (CHE-11125).
--
-- cost_usd_ticks remains strictly provider-reported authoritative spend (NULL
-- when the provider reports no cost). cost_usd_est_ticks stores the server's
-- rate-table estimate in the same 1e-10 USD tick unit (NULL when provider cost
-- is authoritative or when the model is unmapped, so unknown cost is never
-- conflated with $0).
--
-- cost_basis records provenance:
--   'reconciled' : backed by provider-reported cost_usd_ticks
--   'estimated'  : rate-table estimate with complete pricing inputs
--   'incomplete' : snapshot, unmapped model, unverified rate, missing 1h split,
--                  or missing request-level context tier (>200K)
-- NULL on pre-existing rows; readers evaluate fallback provenance on demand.

ALTER TABLE task_usage
    ADD COLUMN IF NOT EXISTS cost_usd_est_ticks BIGINT,
    ADD COLUMN IF NOT EXISTS cost_basis TEXT,
    ADD COLUMN IF NOT EXISTS usage_final BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE task_usage
    DROP CONSTRAINT IF EXISTS chk_task_usage_cost_basis;

ALTER TABLE task_usage
    ADD CONSTRAINT chk_task_usage_cost_basis
    CHECK (cost_basis IS NULL OR cost_basis IN ('reconciled', 'estimated', 'incomplete'));

COMMENT ON COLUMN task_usage.cost_usd_est_ticks IS
    'Server-computed USD estimate in 1e-10 USD ticks from internal/metrics/pricing.go. NULL when cost_usd_ticks is authoritative or when the model is unmapped.';

COMMENT ON COLUMN task_usage.cost_basis IS
    'Provenance of the row''s USD figure: reconciled, estimated, or incomplete. NULL on rows written before CHE-11125.';

COMMENT ON COLUMN task_usage.usage_final IS
    'TRUE once the daemon''s terminal cumulative usage report has been persisted for (task_id, provider, model); prevents late mid-run snapshots from overwriting final usage.';

ALTER TABLE task_usage_hourly
    ADD COLUMN IF NOT EXISTS cost_usd_est_ticks BIGINT,
    ADD COLUMN IF NOT EXISTS incomplete_event_count BIGINT;

COMMENT ON COLUMN task_usage_hourly.cost_usd_est_ticks IS
    'Sum of server-estimated cost_usd_est_ticks for uncosted rows in this hourly bucket when every uncosted row in the bucket has a persisted estimate; NULL on legacy or unmapped buckets.';

COMMENT ON COLUMN task_usage_hourly.incomplete_event_count IS
    'Number of task_usage rows in this hourly bucket whose cost_basis is incomplete (or NULL without provider cost_usd_ticks). NULL on buckets not yet recomputed.';

-- Extend migration 99zzz95's hour-key rollup to restore uncosted_cache_write_1h_tokens
-- (from migration 99c) and populate cost_usd_est_ticks + incomplete_event_count.
CREATE OR REPLACE FUNCTION rollup_task_usage_hourly_window(
    p_from TIMESTAMPTZ,
    p_to   TIMESTAMPTZ
)
RETURNS BIGINT
LANGUAGE plpgsql
AS $$
DECLARE
    v_rows BIGINT;
BEGIN
    IF p_from >= p_to THEN
        RETURN 0;
    END IF;

    WITH
    dirty_hour_keys AS (
        SELECT
            task_usage_hour_bucket(tu.created_at) AS bucket_hour,
            a.workspace_id                        AS workspace_id,
            atq.runtime_id                        AS runtime_id,
            atq.agent_id                          AS agent_id,
            i.project_id                          AS project_id,
            tu.provider                           AS provider,
            tu.model                              AS model
          FROM task_usage tu
          JOIN agent_task_queue atq ON atq.id      = tu.task_id
          JOIN agent            a   ON a.id        = atq.agent_id
          LEFT JOIN issue       i   ON i.id        = atq.issue_id
         WHERE atq.runtime_id IS NOT NULL
           AND (
                (tu.updated_at >= p_from AND tu.updated_at < p_to)
                OR (tu.updated_at IS NULL
                    AND tu.created_at >= p_from
                    AND tu.created_at <  p_to)
           )
        UNION
        SELECT bucket_hour, workspace_id, runtime_id, agent_id,
               project_id, provider, model
          FROM task_usage_hourly_dirty
         WHERE enqueued_at < p_to
    ),
    recomputed AS (
        SELECT
            hk.bucket_hour,
            hk.workspace_id,
            hk.runtime_id,
            hk.agent_id,
            hk.project_id,
            COALESCE(atq.usage_squad_id, atq.squad_id) AS squad_id,
            hk.provider,
            hk.model,
            SUM(tu.input_tokens)::bigint       AS input_tokens,
            SUM(tu.output_tokens)::bigint      AS output_tokens,
            SUM(tu.cache_read_tokens)::bigint  AS cache_read_tokens,
            SUM(tu.cache_write_tokens)::bigint AS cache_write_tokens,
            COALESCE(SUM(tu.cost_usd_ticks), 0)::bigint AS cost_usd_ticks,
            COALESCE(SUM(tu.input_tokens)          FILTER (WHERE tu.cost_usd_ticks IS NULL), 0)::bigint AS uncosted_input_tokens,
            COALESCE(SUM(tu.output_tokens)         FILTER (WHERE tu.cost_usd_ticks IS NULL), 0)::bigint AS uncosted_output_tokens,
            COALESCE(SUM(tu.cache_read_tokens)     FILTER (WHERE tu.cost_usd_ticks IS NULL), 0)::bigint AS uncosted_cache_read_tokens,
            COALESCE(SUM(tu.cache_write_tokens)    FILTER (WHERE tu.cost_usd_ticks IS NULL), 0)::bigint AS uncosted_cache_write_tokens,
            COALESCE(SUM(tu.cache_write_1h_tokens) FILTER (WHERE tu.cost_usd_ticks IS NULL), 0)::bigint AS uncosted_cache_write_1h_tokens,
            CASE
                WHEN COUNT(*) FILTER (WHERE tu.cost_usd_ticks IS NULL) = 0 THEN 0::bigint
                WHEN COUNT(*) FILTER (WHERE tu.cost_usd_ticks IS NULL AND tu.cost_usd_est_ticks IS NULL) = 0
                    THEN COALESCE(SUM(tu.cost_usd_est_ticks) FILTER (WHERE tu.cost_usd_ticks IS NULL), 0)::bigint
                ELSE NULL
            END AS cost_usd_est_ticks,
            COUNT(*) FILTER (WHERE tu.cost_basis = 'incomplete')::bigint AS incomplete_event_count,
            COUNT(DISTINCT tu.task_id)::bigint AS task_count,
            COUNT(*)::bigint                   AS event_count
          FROM dirty_hour_keys hk
          JOIN agent_task_queue atq ON atq.runtime_id  = hk.runtime_id
                                    AND atq.agent_id    = hk.agent_id
          JOIN agent            a   ON a.id            = atq.agent_id
                                    AND a.workspace_id = hk.workspace_id
          LEFT JOIN issue       i   ON i.id            = atq.issue_id
          JOIN task_usage       tu  ON tu.task_id      = atq.id
                                    AND tu.provider    = hk.provider
                                    AND tu.model       = hk.model
                                    AND task_usage_hour_bucket(tu.created_at) = hk.bucket_hour
         WHERE (i.project_id IS NOT DISTINCT FROM hk.project_id)
         GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
    ),
    upserted AS (
        INSERT INTO task_usage_hourly AS d (
            bucket_hour, workspace_id, runtime_id, agent_id,
            project_id, squad_id, provider, model,
            input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
            cost_usd_ticks,
            uncosted_input_tokens, uncosted_output_tokens,
            uncosted_cache_read_tokens, uncosted_cache_write_tokens,
            uncosted_cache_write_1h_tokens,
            cost_usd_est_ticks, incomplete_event_count,
            task_count, event_count
        )
        SELECT
            bucket_hour, workspace_id, runtime_id, agent_id,
            project_id, squad_id, provider, model,
            input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
            cost_usd_ticks,
            uncosted_input_tokens, uncosted_output_tokens,
            uncosted_cache_read_tokens, uncosted_cache_write_tokens,
            uncosted_cache_write_1h_tokens,
            cost_usd_est_ticks, incomplete_event_count,
            task_count, event_count
          FROM recomputed
        ON CONFLICT (bucket_hour, workspace_id, runtime_id, agent_id, project_id, squad_id, provider, model) DO UPDATE
            SET input_tokens                   = EXCLUDED.input_tokens,
                output_tokens                  = EXCLUDED.output_tokens,
                cache_read_tokens              = EXCLUDED.cache_read_tokens,
                cache_write_tokens             = EXCLUDED.cache_write_tokens,
                cost_usd_ticks                 = EXCLUDED.cost_usd_ticks,
                uncosted_input_tokens          = EXCLUDED.uncosted_input_tokens,
                uncosted_output_tokens         = EXCLUDED.uncosted_output_tokens,
                uncosted_cache_read_tokens     = EXCLUDED.uncosted_cache_read_tokens,
                uncosted_cache_write_tokens    = EXCLUDED.uncosted_cache_write_tokens,
                uncosted_cache_write_1h_tokens = EXCLUDED.uncosted_cache_write_1h_tokens,
                cost_usd_est_ticks             = EXCLUDED.cost_usd_est_ticks,
                incomplete_event_count         = EXCLUDED.incomplete_event_count,
                task_count                     = EXCLUDED.task_count,
                event_count                    = EXCLUDED.event_count,
                updated_at                     = now()
        RETURNING 1
    ),
    deleted_empty AS (
        DELETE FROM task_usage_hourly d
         USING dirty_hour_keys hk
         WHERE d.bucket_hour  = hk.bucket_hour
           AND d.workspace_id = hk.workspace_id
           AND d.runtime_id   = hk.runtime_id
           AND d.agent_id     = hk.agent_id
           AND d.project_id IS NOT DISTINCT FROM hk.project_id
           AND d.provider     = hk.provider
           AND d.model        = hk.model
           AND NOT EXISTS (
               SELECT 1 FROM recomputed r
                WHERE r.bucket_hour  = d.bucket_hour
                  AND r.workspace_id = d.workspace_id
                  AND r.runtime_id   = d.runtime_id
                  AND r.agent_id     = d.agent_id
                  AND r.project_id IS NOT DISTINCT FROM d.project_id
                  AND r.squad_id   IS NOT DISTINCT FROM d.squad_id
                  AND r.provider     = d.provider
                  AND r.model        = d.model
           )
        RETURNING 1
    )
    SELECT (SELECT COUNT(*) FROM upserted) + (SELECT COUNT(*) FROM deleted_empty)
      INTO v_rows;

    DELETE FROM task_usage_hourly_dirty WHERE enqueued_at < p_to;

    RETURN v_rows;
END;
$$;
