DROP TRIGGER IF EXISTS issue_wip_stamp ON issue;
DROP FUNCTION IF EXISTS issue_wip_stamp();
DROP FUNCTION IF EXISTS issue_wip_category(UUID, TEXT);
ALTER TABLE issue DROP COLUMN IF EXISTS wip_started_at, DROP COLUMN IF EXISTS wip_owner_id;
