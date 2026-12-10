package migrations

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func TestMigrationNumericPrefixesAreUnique(t *testing.T) {
	files := migrationFilesForLint(t, "*.up.sql")

	const firstUniqueMigrationNumber = 129
	allowedForkCollisions := map[string]string{
		"500_protocol_lint_run":                                 "500_task_message_call_id",
		"501_protocol_lint_run_checked_at_idx":                  "501_runtime_profile_runtime_type",
		"502_channel_reply_delivery":                            "502_issue_checkpoint",
		"503_channel_reply_delivery_turn_index":                 "503_issue_checkpoint_owner_uidx",
		"504_channel_reply_delivery_installation_index":         "504_github_merge_announcement",
		"505_channel_reply_delivery_binding_index":              "505_github_merge_announcement_identity_uidx",
		"506_channel_reply_delivery_attempt_depth":              "506_github_merge_announcement_pending_idx",
		"509_issue_wakeup":                                      "509_stage_completion_wake",
		"510_stage_completion_wake_unique":                      "510_wakeup_id",
		"511_stage_generation_workspace_index":                  "511_wakeup_issue",
		"512_stage_completion_wake_workspace_index":             "512_wakeup_due",
		"513_governance_receipt":                                "513_wakeup_receipt_id",
		"514_governance_receipt_comment_idx":                    "514_wakeup_receipt_key",
		"515_provenance_export_log":                             "515_wakeup_receipt_pending",
		"516_provenance_export_log_workspace_idx":               "516_wakeup_pending_scope",
		"518_governance_case_persistence":                       "518_wakeup_event_capture",
		"519_governance_case_identity_uidx":                     "519_wakeup_event_issue",
		"520_collaboration_wakeup_events":                       "520_governance_case_material_fingerprint_uidx",
		"521_governance_case_workspace_created_idx":             "521_wakeup_workspace_summary",
		"522_governance_case_transition_identity_uidx":          "522_wakeup_run_lookup",
		"523_governance_case_transition_cause_uidx":             "523_wakeup_registration_source",
		"524_governance_case_transition_workspace_created_idx":  "524_wakeup_workspace_history",
		"525_governance_attempt_identity_uidx":                  "525_wakeup_active_runs",
		"526_governance_attempt_active_agent_uidx":              "526_wakeup_terminal_runs",
		"527_governance_attempt_workspace_deadline_idx":         "527_wakeup_receipt_expiry",
		"528_governance_evaluation_workspace_captured_idx":      "528_wakeup_receipt_coalescing",
		"529_governance_evaluation_source_identity_uidx":        "529_wakeup_pending_event",
		"530_governance_evaluation_source_workspace_object_idx": "530_wakeup_bounded_capture",
		"531_governance_evidence_redaction":                     "531_wakeup_actor_filter",
		"532_governance_attempt_workspace_case_created_idx":     "532_wakeup_actor_capture",
		"533_governance_attempt_workspace_created_idx":          "533_wakeup_close_in_app",
		"534_drop_comment_agent_delivery":                       "534_governance_evaluation_workspace_case_captured_idx",
		"535_github_pr_address_index":                           "535_governance_case_transition_workspace_case_created_idx",
		"536_governance_receipt_workspace_comment_created_idx":  "536_issue_duplicate_of",
		"548_governance_workspace_control":                      "548_task_supplement_comment_task_index",
		"549_governance_jev_credential":                         "549_task_supplement_comment_task_primary_key",
		"550_comment_suppressed_agents":                         "550_governance_proposal_task_tokens",
		// Upstream v0.6.2 (CHE-1673) beside fork migrations already applied.
		"564_issue_property_list_types":         "564_wakeup_system_rule_index",
		"565_channel_typing_cleanup":            "565_wakeup_conditions",
		"566_channel_typing_reaction_id_idx":    "566_issue_child_event",
		"567_channel_typing_reaction_retry_idx": "567_issue_child_event_id",
		"568_channel_typing_reaction_gc_idx":    "568_issue_child_event_pending",
		"569_channel_typing_limits":             "569_search_index_change",
		"570_channel_typing_quota_idx":          "570_search_index_change_workspace_index",
		"571_channel_typing_expiry_idx":         "571_search_index_change_changed_at_index",
		"572_channel_typing_abandoned_idx":      "572_governance_budget_window_overlap_idx",
	}
	stemByNumber := make(map[int]string)
	for _, file := range files {
		stem, _, ok := splitMigrationFilename(filepath.Base(file))
		if !ok {
			continue
		}
		prefix, _, ok := strings.Cut(stem, "_")
		if !ok {
			continue
		}
		number, err := strconv.Atoi(prefix)
		if err != nil || number < firstUniqueMigrationNumber {
			continue
		}
		if previous, exists := stemByNumber[number]; exists {
			if allowedForkCollisions[previous] == stem {
				continue
			}
			t.Errorf("migrations %s and %s share numeric prefix %s", previous, stem, prefix)
			continue
		}
		stemByNumber[number] = stem
	}
}

func TestProviderFailureRecoveryMigrationPrefixIsUnique(t *testing.T) {
	files := migrationFilesForLint(t, "*.up.sql")
	targetPrefix := ""

	for _, file := range files {
		stem, _, ok := splitMigrationFilename(filepath.Base(file))
		if !ok || !strings.HasSuffix(stem, "_provider_failure_recovery_effects") {
			continue
		}
		targetPrefix, _, _ = strings.Cut(stem, "_")
		break
	}
	if targetPrefix == "" {
		t.Fatal("provider failure recovery migration is missing")
	}

	for _, file := range files {
		stem, _, ok := splitMigrationFilename(filepath.Base(file))
		if !ok || strings.HasSuffix(stem, "_provider_failure_recovery_effects") {
			continue
		}
		prefix, _, ok := strings.Cut(stem, "_")
		if ok && prefix == targetPrefix {
			t.Errorf("migration %s shares numeric prefix %s with provider_failure_recovery_effects", stem, targetPrefix)
		}
	}
}

func TestProviderFailureRecoveryWakeupIndexIsConcurrentSingleStatement(t *testing.T) {
	const indexName = "provider_failure_recovery_wakeup_idx"
	var indexFiles []string

	for _, file := range migrationFilesForLint(t, "*.up.sql") {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		sql := strings.ToUpper(string(body))
		if !strings.Contains(sql, "INDEX") || !strings.Contains(strings.ToLower(string(body)), indexName) {
			continue
		}
		indexFiles = append(indexFiles, file)
		if !strings.Contains(sql, "CREATE UNIQUE INDEX CONCURRENTLY") {
			t.Errorf("%s must build %s with CREATE UNIQUE INDEX CONCURRENTLY", filepath.Base(file), indexName)
		}
		if n := strings.Count(sql, ";"); n != 1 {
			t.Errorf("%s holds %d statements; a concurrent index build needs its own single-statement file", filepath.Base(file), n)
		}
	}
	if len(indexFiles) != 1 {
		t.Fatalf("want exactly one up migration creating %s, got %v", indexName, indexFiles)
	}
}

func TestMigrationFilesHaveMatchingDirections(t *testing.T) {
	files := migrationFilesForLint(t, "*.sql")

	directionsByStem := make(map[string]map[string]bool)
	for _, file := range files {
		stem, direction, ok := splitMigrationFilename(filepath.Base(file))
		if !ok {
			continue
		}
		if directionsByStem[stem] == nil {
			directionsByStem[stem] = make(map[string]bool)
		}
		directionsByStem[stem][direction] = true
	}

	for stem, directions := range directionsByStem {
		if !directions["up"] || !directions["down"] {
			t.Errorf("migration %s must have both .up.sql and .down.sql files", stem)
		}
	}
}

func migrationFilesForLint(t *testing.T, pattern string) []string {
	t.Helper()

	dir := realMigrationsDir(t)
	files, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no migration files matched %s in %s", pattern, dir)
	}
	sort.Strings(files)
	return files
}

func realMigrationsDir(t *testing.T) string {
	t.Helper()

	// Relative to the package directory go test runs in; runtime.Caller
	// would return a module path under -trimpath.
	dir, err := filepath.Abs(filepath.Join("..", "..", "migrations"))
	if err != nil {
		t.Fatalf("resolve migrations dir: %v", err)
	}
	return dir
}

func splitMigrationFilename(name string) (stem, direction string, ok bool) {
	for _, candidateDirection := range []string{"up", "down"} {
		suffix := fmt.Sprintf(".%s.sql", candidateDirection)
		if strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(name, suffix), candidateDirection, true
		}
	}
	return "", "", false
}

var (
	sqlBlockCommentRe   = regexp.MustCompile(`(?s)/\*.*?\*/`)
	sqlLineCommentRe    = regexp.MustCompile(`--[^\n]*`)
	foreignKeyOrCascRe  = regexp.MustCompile(`(?i)\b(?:FOREIGN\s+KEY\b|REFERENCES\s+(?:"?[a-zA-Z_][a-zA-Z0-9_$]*"?(?:\."?[a-zA-Z_][a-zA-Z0-9_$]*"?)?)|ON\s+(?:DELETE|UPDATE)\s+CASCADE\b)`)
	createIndexRe       = regexp.MustCompile(`(?i)\bCREATE\s+(?:UNIQUE\s+)?INDEX\b(\s+CONCURRENTLY\b)?`)
	concurrentIndexOpRe = regexp.MustCompile(`(?i)\b(?:CREATE\s+(?:UNIQUE\s+)?|DROP\s+)INDEX\s+CONCURRENTLY\b`)
)

func stripSQLComments(sqlText string) string {
	noBlock := sqlBlockCommentRe.ReplaceAllString(sqlText, " ")
	return sqlLineCommentRe.ReplaceAllString(noBlock, "")
}

func countSQLStatements(cleanSQL string) int {
	// Split on top-level semicolons, ignoring semicolons inside single-quoted
	// strings or dollar-quoted blocks ($tag$...$tag$).
	count := 0
	hasToken := false
	inSingleQuote := false
	dollarTag := ""

	for i := 0; i < len(cleanSQL); i++ {
		ch := cleanSQL[i]
		if dollarTag != "" {
			if strings.HasPrefix(cleanSQL[i:], dollarTag) {
				i += len(dollarTag) - 1
				dollarTag = ""
			}
			continue
		}
		if inSingleQuote {
			if ch == '\'' {
				if i+1 < len(cleanSQL) && cleanSQL[i+1] == '\'' {
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if ch == '\'' {
			inSingleQuote = true
			hasToken = true
			continue
		}
		if ch == '$' {
			end := i + 1
			for end < len(cleanSQL) && (cleanSQL[end] == '_' || (cleanSQL[end] >= 'a' && cleanSQL[end] <= 'z') || (cleanSQL[end] >= 'A' && cleanSQL[end] <= 'Z') || (cleanSQL[end] >= '0' && cleanSQL[end] <= '9')) {
				end++
			}
			if end < len(cleanSQL) && cleanSQL[end] == '$' {
				dollarTag = cleanSQL[i : end+1]
				hasToken = true
				i = end
				continue
			}
		}
		if ch == ';' {
			if hasToken {
				count++
				hasToken = false
			}
			continue
		}
		if ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			hasToken = true
		}
	}
	if hasToken {
		count++
	}
	return count
}

func migrationPrefixNumber(name string) (int, bool) {
	stem, _, ok := splitMigrationFilename(name)
	if !ok {
		return 0, false
	}
	prefix, _, ok := strings.Cut(stem, "_")
	if !ok {
		return 0, false
	}
	num, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, false
	}
	return num, true
}

func checkMigrationNoForeignKeys(sqlText string) string {
	clean := stripSQLComments(sqlText)
	if m := foreignKeyOrCascRe.FindString(clean); m != "" {
		return fmt.Sprintf("contains forbidden foreign key / cascade clause %q; enforce relationships and cleanup in application code", m)
	}
	return ""
}

func checkMigrationIndexesUseConcurrently(sqlText string) string {
	clean := stripSQLComments(sqlText)
	for _, match := range createIndexRe.FindAllStringSubmatch(clean, -1) {
		if strings.TrimSpace(match[1]) == "" {
			return fmt.Sprintf("uses %q without CONCURRENTLY; build every migration index with CREATE [UNIQUE] INDEX CONCURRENTLY in its own single-statement file", strings.TrimSpace(match[0]))
		}
	}
	return ""
}

func checkConcurrentIndexSingleStatement(sqlText string) string {
	clean := stripSQLComments(sqlText)
	if !concurrentIndexOpRe.MatchString(clean) {
		return ""
	}
	if n := countSQLStatements(clean); n > 1 {
		return fmt.Sprintf("combines CONCURRENTLY index DDL with %d statements; each concurrent index operation must live in its own single-statement migration file", n)
	}
	return ""
}

// Pre-v0.14.3 fork migrations already shipped on main before upstream added
// TestMigrationsNoForeignKeysOrCascades; keep frozen and never extend.
var legacyForkNoForeignKeyMigrations = map[string]bool{
	"600_decision_dependents.up.sql":          true,
	"689_issue_requested_by.up.sql":           true,
	"697_decision_expiry_digest.up.sql":       true,
	"699_comment_trigger_rate_limit.up.sql":   true,
	"863_recovery_claim.up.sql":               true,
	"935_stage_queue_waiting.up.sql":          true,
	"947_member_setting.up.sql":               true,
	"961_issue_idle_guard.up.sql":             true,
	"972_provider_breaker.up.sql":             true,
	"985_issue_decision_park.up.sql":          true,
	"99979_issue_description_revision.up.sql": true,
	"999992_github_release_deploy.up.sql":     true,
}

// Pre-v0.14.3 fork migrations already shipped on main before upstream added
// TestMigrationsIndexesUseConcurrently; keep frozen and never extend.
var legacyForkNonConcurrentIndexMigrations = map[string]bool{
	"592_provider_failure_recovery.up.sql": true,
	"670_run_gate_event.up.sql":            true,
	"697_decision_expiry_digest.up.sql":    true,
	"9999940_guard_decision.up.sql":        true,
}

func TestMigrationsNoForeignKeysOrCascades(t *testing.T) {
	// Historical migrations through 113 predated the application-layer relationship rule.
	const firstNoForeignKeyMigration = 114
	for _, file := range migrationFilesForLint(t, "*.up.sql") {
		base := filepath.Base(file)
		num, ok := migrationPrefixNumber(base)
		if !ok || num < firstNoForeignKeyMigration || legacyForkNoForeignKeyMigrations[base] {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", base, err)
		}
		if reason := checkMigrationNoForeignKeys(string(raw)); reason != "" {
			t.Errorf("%s: %s", base, reason)
		}
	}
}

func TestMigrationsIndexesUseConcurrently(t *testing.T) {
	// Historical migrations through 133 predated the CONCURRENTLY-only index rule.
	const firstConcurrentOnlyMigration = 134
	for _, file := range migrationFilesForLint(t, "*.up.sql") {
		base := filepath.Base(file)
		num, ok := migrationPrefixNumber(base)
		if !ok || num < firstConcurrentOnlyMigration || legacyForkNonConcurrentIndexMigrations[base] {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", base, err)
		}
		if reason := checkMigrationIndexesUseConcurrently(string(raw)); reason != "" {
			t.Errorf("%s: %s", base, reason)
		}
	}
}

func TestConcurrentIndexMigrationsAreSingleStatement(t *testing.T) {
	for _, file := range migrationFilesForLint(t, "*.sql") {
		base := filepath.Base(file)
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", base, err)
		}
		if reason := checkConcurrentIndexSingleStatement(string(raw)); reason != "" {
			t.Errorf("%s: %s", base, reason)
		}
	}
}

func TestMigrationSQLLintHelpers(t *testing.T) {
	t.Run("foreign key and cascade detection", func(t *testing.T) {
		bad := []string{
			"ALTER TABLE foo ADD CONSTRAINT fk FOREIGN KEY (bar_id) REFERENCES bar(id);",
			"CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace(id));",
			"CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace ( id ));",
			`CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace("id"));`,
			"CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace);",
			`CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES "workspace"(id));`,
			`CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES public."workspace"(id));`,
			"ALTER TABLE foo ADD COLUMN bar_id UUID ON DELETE CASCADE;",
			"ALTER TABLE foo ADD COLUMN bar_id UUID ON UPDATE CASCADE;",
		}
		for _, sql := range bad {
			if checkMigrationNoForeignKeys(sql) == "" {
				t.Errorf("expected violation for %q", sql)
			}
		}
		good := []string{
			"-- No FOREIGN KEY or REFERENCES workspace(id) ON DELETE CASCADE here\nCREATE TABLE foo (id UUID PRIMARY KEY, workspace_id UUID NOT NULL);",
			"/* FOREIGN KEY (a) REFERENCES b(id) */\nALTER TABLE foo ADD COLUMN note TEXT;",
		}
		for _, sql := range good {
			if reason := checkMigrationNoForeignKeys(sql); reason != "" {
				t.Errorf("unexpected violation for %q: %s", sql, reason)
			}
		}
	})

	t.Run("CONCURRENTLY index detection", func(t *testing.T) {
		bad := []string{
			"CREATE INDEX idx_foo_ws ON foo (workspace_id);",
			"CREATE UNIQUE INDEX IF NOT EXISTS idx_foo_ws ON foo (workspace_id);",
		}
		for _, sql := range bad {
			if checkMigrationIndexesUseConcurrently(sql) == "" {
				t.Errorf("expected violation for %q", sql)
			}
		}
		good := []string{
			"-- CREATE INDEX idx_old ON foo (a)\nCREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foo_ws ON foo (workspace_id);",
			"CREATE UNIQUE INDEX CONCURRENTLY idx_foo_uniq ON foo (workspace_id, name);",
		}
		for _, sql := range good {
			if reason := checkMigrationIndexesUseConcurrently(sql); reason != "" {
				t.Errorf("unexpected violation for %q: %s", sql, reason)
			}
		}
	})

	t.Run("single-statement CONCURRENTLY detection", func(t *testing.T) {
		bad := []string{
			"CREATE TABLE foo (id UUID PRIMARY KEY);\nCREATE INDEX CONCURRENTLY idx_foo ON foo (id);",
			"DROP INDEX CONCURRENTLY IF EXISTS idx_a;\nDROP INDEX CONCURRENTLY IF EXISTS idx_b;",
		}
		for _, sql := range bad {
			if checkConcurrentIndexSingleStatement(sql) == "" {
				t.Errorf("expected violation for %q", sql)
			}
		}
		good := []string{
			"-- Leading comment;\nCREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foo ON foo (id) WHERE note <> 'a;b';",
			"DO $$ BEGIN PERFORM 1; PERFORM 2; END $$;",
		}
		for _, sql := range good {
			if reason := checkConcurrentIndexSingleStatement(sql); reason != "" {
				t.Errorf("unexpected violation for %q: %s", sql, reason)
			}
		}
	})
}
