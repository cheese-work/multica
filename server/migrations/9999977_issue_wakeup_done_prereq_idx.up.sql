-- Support effective-due lookups for enabled done-prerequisite wakeups.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_wakeup_done_prereq_lookup
    ON issue_wakeup (workspace_id, (condition->>'issue_id'))
    WHERE enabled AND disabled_at IS NULL
      AND condition->>'type' = 'other_issue'
      AND condition->>'state' = 'done';
