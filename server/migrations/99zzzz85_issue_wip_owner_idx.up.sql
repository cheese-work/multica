-- CHE-12943: per-owner WIP count reads only stamped issues.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_wip_owner ON issue (workspace_id, wip_owner_id) WHERE wip_started_at IS NOT NULL;
