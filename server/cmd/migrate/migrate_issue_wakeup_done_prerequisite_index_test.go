package main

import (
	"strings"
	"testing"
)

const (
	issueWakeupDonePrerequisiteIndexVersion = "9999977_issue_wakeup_done_prereq_idx"
	issueWakeupDonePrerequisiteIndexName    = "idx_issue_wakeup_done_prereq_lookup"
)

func TestIssueWakeupDonePrerequisiteIndexMigrationFollowsTheRules(t *testing.T) {
	t.Parallel()

	if got := concurrentIndexCleanups[issueWakeupDonePrerequisiteIndexVersion]; got != issueWakeupDonePrerequisiteIndexName {
		t.Errorf("cleanup index = %q, want %q", got, issueWakeupDonePrerequisiteIndexName)
	}
	req := requiredConcurrentIndexes[issueWakeupDonePrerequisiteIndexVersion]
	wantColumns := []string{"workspace_id", "((condition ->> 'issue_id'::text))"}
	wantPredicate := "enabled AND disabled_at IS NULL AND condition->>'type'::text = 'other_issue'::text AND condition->>'state'::text = 'done'::text"
	if req.IndexRegclass != issueWakeupDonePrerequisiteIndexName || req.TableRegclass != "issue_wakeup" || req.Unique ||
		!equalIndexColumns(req.Columns, wantColumns) || normalizeIndexPredicate(req.Predicate) != normalizeIndexPredicate(wantPredicate) {
		t.Errorf("required index = %+v", req)
	}

	up := strings.TrimSpace(stripSQLComments(readWakeupMigration(t, issueWakeupDonePrerequisiteIndexVersion, "up")))
	if strings.Count(up, ";") != 1 || !strings.HasPrefix(up, "CREATE INDEX CONCURRENTLY IF NOT EXISTS "+issueWakeupDonePrerequisiteIndexName) {
		t.Errorf("up must be one concurrent, re-runnable index build:\n%s", up)
	}
	for _, clause := range []string{
		"ON issue_wakeup (workspace_id, (condition->>'issue_id'))",
		"WHERE enabled AND disabled_at IS NULL",
		"AND condition->>'type' = 'other_issue'",
		"AND condition->>'state' = 'done'",
	} {
		if !strings.Contains(up, clause) {
			t.Errorf("up migration is missing %q:\n%s", clause, up)
		}
	}

	down := strings.TrimSpace(stripSQLComments(readWakeupMigration(t, issueWakeupDonePrerequisiteIndexVersion, "down")))
	if strings.Count(down, ";") != 1 || !strings.HasPrefix(down, "DROP INDEX CONCURRENTLY IF EXISTS "+issueWakeupDonePrerequisiteIndexName) {
		t.Errorf("down must be one concurrent, re-runnable index drop:\n%s", down)
	}
}
