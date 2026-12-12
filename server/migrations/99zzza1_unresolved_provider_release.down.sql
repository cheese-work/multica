-- The old controller stores this state on the unknown breaker. Refuse a
-- conflicting rollback rather than discard either canary state.
INSERT INTO provider_breaker (workspace_id, provider, canary_task_id, canary_cool_off_s,
    next_canary_at, canary_starts, last_release_at, version)
SELECT workspace_id, 'unknown', canary_task_id, canary_cool_off_s,
    next_canary_at, canary_starts, last_release_at, version
FROM unresolved_provider_release;
DROP TABLE unresolved_provider_release;
