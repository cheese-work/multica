package main

import (
	"strings"
	"testing"
)

func TestCHE11431QueryIndexesAreConcurrentAndRecoverable(t *testing.T) {
	t.Parallel()
	indexes := []struct {
		version, name, table, columns, predicate string
	}{
		{"99zzza1_issue_wakeup_receipt_mergeability_head_sha_idx", "issue_wakeup_receipt_mergeability_head_sha_idx", "issue_wakeup_receipt", "wakeup_id", "event_type = 'pr.mergeability'"},
		{"99zzza2_decision_request_live_intent_idx", "decision_request_live_intent_idx", "decision_request", "decision_intent_id", "status <> 'cancelled'"},
		{"99zzza3_issue_wakeup_receipt_checks_failed_head_sha_idx", "issue_wakeup_receipt_checks_failed_head_sha_idx", "issue_wakeup_receipt", "wakeup_id", "event_type = 'pr.checks_failed'"},
		{"99zzza4_issue_wakeup_receipt_dirty_mergeability_idx", "issue_wakeup_receipt_dirty_mergeability_idx", "issue_wakeup_receipt", "wakeup_id", "DIRTY"},
		{"99zzza5_issue_wakeup_receipt_pr_event_started_task_idx", "issue_wakeup_receipt_pr_event_started_task_idx", "issue_wakeup_receipt", "task_id", "event_type = 'pr.event'"},
	}
	for _, index := range indexes {
		index := index
		t.Run(index.name, func(t *testing.T) {
			if got := concurrentIndexCleanups[index.version]; got != index.name {
				t.Fatalf("up cleanup registration = %q", got)
			}
			if got := concurrentDownIndexCleanups[index.version]; got != index.name {
				t.Fatalf("down cleanup registration = %q", got)
			}
			req, ok := requiredConcurrentIndexes[index.version]
			if !ok || req.IndexRegclass != index.name || req.TableRegclass != index.table || req.Unique || len(req.Columns) == 0 || !strings.Contains(strings.Join(req.Columns, " "), index.columns) || !strings.Contains(req.Predicate, index.predicate) {
				t.Fatalf("required concurrent index registration = %+v, exists=%v", req, ok)
			}
			if index.version == "99zzza4_issue_wakeup_receipt_dirty_mergeability_idx" && req.Columns[2] != "COALESCE((payload ->> 'base_sha'::text), ''::text)" {
				t.Fatalf("dirty mergeability key definition = %q", req.Columns[2])
			}
			up := strings.TrimSpace(stripSQLComments(readWakeupMigration(t, index.version, "up")))
			if strings.Count(up, ";") != 1 || !strings.HasPrefix(strings.ToUpper(up), "CREATE INDEX CONCURRENTLY IF NOT EXISTS "+strings.ToUpper(index.name)) || !strings.Contains(up, index.table) || !strings.Contains(up, index.predicate) {
				t.Fatalf("invalid up migration:\n%s", up)
			}
			down := strings.TrimSpace(stripSQLComments(readWakeupMigration(t, index.version, "down")))
			if strings.Count(down, ";") != 1 || !strings.HasPrefix(strings.ToUpper(down), "DROP INDEX CONCURRENTLY IF EXISTS "+strings.ToUpper(index.name)) {
				t.Fatalf("invalid down migration:\n%s", down)
			}
		})
	}
}
