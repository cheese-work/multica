-- The fork's 813_decision_answer_feed owns personal_access_token.scopes
-- (NOT NULL DEFAULT '{}'); this upstream migration only adds it when absent.
-- Dropping it on rollback would turn every scoped token into a full-access
-- token, so the down step removes only the column this migration introduced.
ALTER TABLE personal_access_token DROP COLUMN IF EXISTS workspace_id;
