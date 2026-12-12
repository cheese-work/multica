-- Bound per-issue comment search and latest-snippet lookup to one workspace+issue slice (CHE-11961).
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_comment_search_text_workspace_issue
    ON comment_search_text (workspace_id, issue_id, created_at DESC, comment_id DESC);
