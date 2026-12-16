-- A refused comment reply keeps the id of the comment it replied under
-- (CHE-10352), so ask recovery can post its notice in that thread instead of
-- opening a second top-level thread. No foreign keys (repo rule).
ALTER TABLE ask_guard_event ADD COLUMN IF NOT EXISTS parent_comment_id uuid;
