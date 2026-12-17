CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS workspace_preset_one_default_uq ON workspace_preset (workspace_id) WHERE is_default;
