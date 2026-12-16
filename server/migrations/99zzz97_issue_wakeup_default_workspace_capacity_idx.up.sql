CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_wakeup_default_workspace_capacity_idx
 ON issue_wakeup(workspace_id, id)
 WHERE enabled AND system_rule IS NULL AND default_rule_key IS NOT NULL;
