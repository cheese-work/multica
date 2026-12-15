package testutil

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// sharedSchemaChange matches the statements that take a table lock strong
// enough to queue every other session touching that table.
var sharedSchemaChange = regexp.MustCompile(`(?i)\b(CREATE|DROP)\s+(OR\s+REPLACE\s+)?(CONSTRAINT\s+)?TRIGGER\b|\bALTER\s+TABLE\b`)

// ownDatabase lists the test code that runs its schema changes against a
// database or schema of its own rather than the one every package shares.
var ownDatabase = map[string]bool{
	"cmd/migrate":         true, // migration fixtures, own databases
	"internal/migrations": true, // migration fixtures, own databases
	"internal/attributionbackfill/backfill_test.go":               true, // own schema
	"internal/maintenance/job_test.go":                            true, // own schema
	"internal/service/delegated_failure_recovery_settled_test.go": true, // IsolatedDB
	"internal/service/task_claim_trigger_test.go":                 true, // IsolatedDB
}

// forkSharedSchemaChanges lists the fork's test files that predate this guard
// and still send a schema change for the shared database straight to the pool
// (CHE-12848, merged from upstream). Convert each to ExecDDL and remove it from
// the list; a file not listed here is held to the rule.
var forkSharedSchemaChanges = map[string]bool{
	"cmd/server/chat_compact_rule_e_barrier_test.go":               true,
	"internal/ciwatch/ledger_test.go":                              true,
	"internal/daemon/script_chain_test.go":                         true,
	"internal/handler/agent_decision_delegate_reader_test.go":      true,
	"internal/handler/agent_decision_settlement_test.go":           true,
	"internal/handler/agent_decision_veto_test.go":                 true,
	"internal/handler/agent_env_facade_test.go":                    true,
	"internal/handler/agent_env_patch_test.go":                     true,
	"internal/handler/ask_recovery_typed_test.go":                  true,
	"internal/handler/audit_membership_test.go":                    true,
	"internal/handler/audit_profilemcp_test.go":                    true,
	"internal/handler/audit_squadskill_test.go":                    true,
	"internal/handler/audit_test.go":                               true,
	"internal/handler/audit_wssettings_test.go":                    true,
	"internal/handler/chat_claim_dm_lock_test.go":                  true,
	"internal/handler/chat_rename_test.go":                         true,
	"internal/handler/compact_notice_injected_failure_test.go":     true,
	"internal/handler/daemon_start_claim_test.go":                  true,
	"internal/handler/decision_action_agent_skills_test.go":        true,
	"internal/handler/decision_action_run_budget_raise_test.go":    true,
	"internal/handler/decision_request_owner_script_guard_test.go": true,
	"internal/handler/decision_wait_close_test.go":                 true,
	"internal/handler/decision_wake_trigger_test.go":               true,
	"internal/handler/dm_progress_reparent_test.go":                true,
	"internal/handler/github_dispatch_halt_test.go":                true,
	"internal/handler/github_intake_worker_test.go":                true,
	"internal/handler/idle_started_guard_act_recovery_test.go":     true,
	"internal/handler/idle_started_guard_act_test.go":              true,
	"internal/handler/issue_handoff_dispatch_test.go":              true,
	"internal/handler/issue_handoff_operation_test.go":             true,
	"internal/handler/issue_handoff_wakeup_test.go":                true,
	"internal/handler/issue_metadata_declared_test.go":             true,
	"internal/handler/issue_status_history_test.go":                true,
	"internal/handler/issue_workflow_deferred_switch_test.go":      true,
	"internal/handler/issue_workflow_failover_decision_test.go":    true,
	"internal/handler/issue_workflow_idle_switch_test.go":          true,
	"internal/handler/member_background_agents_cancel_test.go":     true,
	"internal/handler/pr_attention_wakeup_che1417_r1_test.go":      true,
	"internal/handler/pr_attention_wakeup_che1417_r2_test.go":      true,
	"internal/handler/pr_manual_link_test.go":                      true,
	"internal/handler/pr_merge_bridge_che5245_test.go":             true,
	"internal/handler/run_budget_boundary_leak_test.go":            true,
	"internal/handler/run_budget_review_test.go":                   true,
	"internal/handler/run_gate_capture_test.go":                    true,
	"internal/handler/status_history_writers_test.go":              true,
	"internal/handler/task_taint_paths_test.go":                    true,
	"internal/handler/wakeup_definition_test.go":                   true,
	"internal/handler/workflow_failover_acceptance_test.go":        true,
	"internal/handler/workflow_role_test.go":                       true,
	"internal/handler/workflow_webhook_test.go":                    true,
	"internal/handler/workspace_wakeups_pause_race_test.go":        true,
	"internal/middleware/workspace_unknown_role_test.go":           true,
	"internal/service/autopilot_breaker_queue_test.go":             true,
	"internal/service/provider_held_retry_integration_test.go":     true,
	"internal/service/qoder_status_history_test.go":                true,
	"internal/service/release_issue_test.go":                       true,
	"internal/service/run_gate_capture_test.go":                    true,
	"internal/service/stage_queue_test.go":                         true,
	"internal/service/task_batch_claim_deferred_test.go":           true,
	"internal/service/wakeup_at_fence_test.go":                     true,
	"internal/service/wakeup_custom_sweep_test.go":                 true,
}

// rawExec are the pgx and Fixture methods that send SQL without ExecDDL's
// bounded lock wait.
var rawExec = map[string]bool{"Exec": true, "Query": true, "QueryRow": true}

// Test code must send schema changes for the shared database through ExecDDL;
// its comment explains how a raw one stalls, and can hang, the whole suite.
func TestSharedDatabaseSchemaChangesUseExecDDL(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var violations []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if forkSharedSchemaChanges[rel] {
			return nil
		}
		if ownDatabase[rel] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !rawExec[sel.Sel.Name] {
				return true
			}
			for _, arg := range call.Args {
				if sharedSchemaChange.MatchString(stringLiterals(arg)) {
					violations = append(violations, rel+":"+strconv.Itoa(fset.Position(call.Pos()).Line))
					break
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("scan test files: %v", err)
	}
	for _, v := range violations {
		t.Errorf("%s: run this schema change through testutil.ExecDDL, or list the file in ownDatabase if it targets a database of its own", v)
	}
}

// stringLiterals joins every string literal inside expr, which covers SQL
// passed directly, through fmt.Sprintf, or built by concatenation.
func stringLiterals(expr ast.Expr) string {
	var b strings.Builder
	ast.Inspect(expr, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil {
				b.WriteString(s)
				b.WriteByte(' ')
			}
		}
		return true
	})
	return b.String()
}
