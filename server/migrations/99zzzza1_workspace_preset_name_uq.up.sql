CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS workspace_preset_name_uq ON workspace_preset (workspace_id, name);
