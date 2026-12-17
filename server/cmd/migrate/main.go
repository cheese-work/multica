package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/attributionbackfill"
	"github.com/multica-ai/multica/server/internal/chatoriginbackfill"
	"github.com/multica-ai/multica/server/internal/dbstartup"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/migrations"
	"github.com/multica-ai/multica/server/internal/taskusagebackfill"
)

// preMigrationHook runs work that must happen before a specific migration is
// applied in the direction whose hook map selected it. Hooks are idempotent and
// must not depend on the migration loop's session-pinned advisory lock
// — they run on the pool, not on the loop's pinned conn, so they can
// safely acquire other session-level locks (e.g. advisory lock 4246
// for the task_usage hourly rollup).
//
// Returning an error aborts the migration run. The corresponding migration is
// not added to (up) or removed from (down) schema_migrations, so the next run
// retries the hook + migration.
type preMigrationHook func(ctx context.Context, pool *pgxpool.Pool) error

// migrationCondition decides whether a pending migration's SQL should execute.
// A false result still records the migration as applied (or rolled back), which
// lets one migration encode environment-specific DDL without blocking later
// versions. Conditions must be read-only and idempotent; schema changes belong
// in the migration file so they remain visible to review and rollback tooling.
type migrationCondition func(ctx context.Context, conn *pgxpool.Conn) (apply bool, reason string, err error)

// usableIndexRequirement describes the exact index shape that may replace a
// fallback. Checking only extension or relation existence is unsafe: historical
// pg_bigm migrations swallowed CREATE INDEX errors, and an interrupted
// concurrent build can leave an INVALID relation with the expected name.
type usableIndexRequirement struct {
	IndexRegclass string
	TableRegclass string
	AccessMethod  string
	OperatorClass string
	Expression    string
	Extension     string
}

var commentContentBigramIndex = usableIndexRequirement{
	IndexRegclass: "public.idx_comment_content_bigm",
	TableRegclass: "public.comment",
	AccessMethod:  "gin",
	OperatorClass: "gin_bigm_ops",
	Expression:    "lower(content)",
	Extension:     "pg_bigm",
}

// extensionOperatorClass names an operator class a migration writes literally
// into a CREATE INDEX, together with the extension that must own it. A
// migration cannot both build concurrently and swallow a missing extension in a
// DO ... EXCEPTION block, so the ones that need an optional opclass are gated on
// this instead.
type extensionOperatorClass struct {
	AccessMethod  string
	OperatorClass string
	Extension     string
}

// pgBigmOperatorClass gates migrations that build optional pg_bigm indexes.
// pg_bigm ships with neither core Postgres nor the pgvector image CI and
// self-hosted deployments run, so those migrations must remain safe when the
// operator class is unavailable.
var pgBigmOperatorClass = extensionOperatorClass{
	AccessMethod:  "gin",
	OperatorClass: "gin_bigm_ops",
	Extension:     "pg_bigm",
}

// preMigrationHooks wires migration version → hook. The version key is
// the file basename without the `.up.sql` suffix, matching what
// `migrations.ExtractVersion` returns.
//
// MUL-2957: the v0.3.4 → current direct-upgrade path needs the hourly
// rollup seeded BEFORE migration 103 evaluates its fail-closed lag
// guard, because at `cmd/migrate up` time the server has not yet
// started so neither the legacy pg_cron job nor the new app scheduler
// can advance the watermark. The hook runs the same idempotent
// monthly-slice backfill that
// `cmd/backfill_task_usage_hourly` exposes to operators.
//
// MUL-4897 / GH #5544: migration 198 VALIDATEs the strict attribution
// constraint installed by 197, which drops migration 190's
// originator_source IS NULL exemption. Self-hosted databases never ran the
// out-of-band backfill that Multica's cloud did, so their legacy rows make
// 198 fail closed and the backend refuses to start. The hook reconciles
// those rows (accountable_user_id := originator_user_id) idempotently BEFORE
// VALIDATE, so a stuck-at-197 instance auto-heals on `migrate up` with no
// manual SQL. A higher-numbered migration cannot help — the instance never
// reaches a version above the failing 198.
//
// GH #6388: migration 257 builds a replacement unique index concurrently. A
// failed build can leave an INVALID relation that IF NOT EXISTS would otherwise
// mistake for a successful retry. The hook removes only that invalid leftover;
// migration 257 can then rebuild it while the valid v1 index remains in place.
//
// MUL-5823: migration 261 replaces the terminal-task partial index the same
// way, so it carries the same hazard — an INVALID v2 leftover recorded as
// success would let migration 262 drop the still-valid v1, leaving all four
// dashboard rollups on a full table scan.
// concurrentIndexCleanups maps a migration version to the index it builds with
// CREATE INDEX CONCURRENTLY. Every entry gets an invalid-index cleanup hook, so
// an interrupted build cannot be mistaken for success on retry.
//
// The mapping is data rather than individual hand-written hook registrations so a
// test can check each entry against the index its migration file actually
// creates — a typo here would be invisible at runtime, because a hook that names
// a nonexistent index is a silent no-op.
//
// MUL-5999: migrations 273–277 each build one index concurrently, three of them
// on hot tables (agent_task_queue is the largest table in the database). They
// carry the same hazard as 257 / 261: an interrupted build leaves an INVALID
// index of the same name, `IF NOT EXISTS` then skips the rebuild, the runner
// records the migration as applied, and the queries that need the index silently
// stay on a full scan — the exact regression these migrations exist to fix.
//
// MUL-6288: registration used to be opt-in per batch, so 316 / 317 / 326 / 328 /
// 330 / 331 shipped without a hook and the hazard came back. The map is now
// total — every up migration that builds an index concurrently is listed, the
// same invariant `concurrentDownIndexCleanups` already holds for rollbacks — and
// TestEveryConcurrentUpBuildHasCleanup fails the build if a new migration is
// added without its entry. Registering the already-applied historical
// migrations costs one to_regclass lookup each, and only on a database where
// they are still pending: a fresh self-hosted install, which is exactly where an
// interrupted build would otherwise leave a permanently unusable index.
var concurrentIndexCleanups = map[string]string{
	// v0.10.0 merge (CHE-7023): migrations that build an index concurrently on up
	// but were never registered. Without a hook an interrupted build leaves an
	// INVALID index that `IF NOT EXISTS` skips on retry.
	// v0.14.1 upstream sync (CHE-11436):
	// v0.14.2/v0.14.3 upstream sync (CHE-11951):
	// v0.15.0 upstream sync (CHE-12509): upstream 789-813 renumbered to
	// 99zzzz58-99zzzz82 (same suffixes).
	// CHE-12943: per-owner WIP start stamp.
	"99zzzz96_lark_app_connection_workspace_idx":                "idx_lark_app_connection_workspace",
	"99zzzz95_channel_chat_session_binding_chat_idx":            "idx_channel_chat_session_binding_chat",
	"99zzzz94_lark_app_connection_owner_ws_idx":                 "uq_lark_app_connection_owner_ws",
	"99zzzz85_agent_seed_key_idx":                               "idx_agent_workspace_seed_key",
	"99zzzz86_agent_runtime_pool_runtime_idx":                   "idx_agent_runtime_pool_runtime",
	"99zzzz57_issue_pr_event_pending_index":                     "idx_issue_pr_event_next_turn_pending",
	"99zzzza1_workspace_preset_name_uq":                         "workspace_preset_name_uq",
	"99zzzza2_workspace_preset_one_default_uq":                  "workspace_preset_one_default_uq",
	"99zzzz56_chat_session_runtime_override_index":              "idx_chat_session_runtime_override_id",
	"942_issue_workflow_lint_override_log_idx":                  "idx_issue_workflow_lint_override_workflow",
	"9999918_skill_version_index":                               "idx_skill_version_skill_version",
	"962_agent_task_queue_one_active_per_chat":                  "idx_agent_task_queue_one_active_per_chat",
	"901_workspace_audit_event_workspace_at_index":              "idx_workspace_audit_event_workspace_at",
	"881_decision_request_proposal_fingerprint_idx":             "idx_decision_request_open_proposal",
	"893_issue_search_text_title_trgm_idx":                      "idx_issue_search_text_title_trgm",
	"894_issue_search_text_description_trgm_idx":                "idx_issue_search_text_description_trgm",
	"895_comment_search_text_content_trgm_idx":                  "idx_comment_search_text_content_trgm",
	"937_system1_observation_decision_subject_idx":              "system1_observation_decision_subject",
	"938_system1_observation_precedent_idx":                     "system1_observation_precedent",
	"939_system1_observation_routing_subject_idx":               "system1_observation_routing_subject",
	"994_ci_watch_config_repo_uidx":                             "ci_watch_config_repo_uidx",
	"995_ci_failure_event_run_attempt_uidx":                     "ci_failure_event_run_attempt_uidx",
	"996_ci_watch_action_key_uidx":                              "ci_watch_action_key_uidx", // gitleaks:allow
	"997_ci_signature_owner_signature_uidx":                     "ci_signature_owner_signature_uidx",
	"998_ci_signature_owner_issue_uidx":                         "ci_signature_owner_issue_uidx",
	"999n_task_pr_event_delivery_wakeup_idx":                    "task_pr_event_delivery_wakeup_idx",
	"999n_daemon_update_cycle_fire_uidx":                        "daemon_update_cycle_fire_uidx",
	"999o_daemon_update_cycle_open_uidx":                        "daemon_update_cycle_open_uidx",
	"999_ci_failure_event_created_at_idx":                       "ci_failure_event_created_at_idx",
	"999c_ci_watch_event_notify_uidx":                           "ci_watch_event_notify_uidx",
	"9999939_agent_task_handoff_dispatch_idx":                   "agent_task_queue_handoff_dispatch_uidx",
	"999f_task_supplement_replay_due_idx":                       "task_supplement_replay_due_idx",
	"9992_system1_observation_ci_event_subject_idx":             "system1_observation_ci_event_subject",
	"99953_system1_observation_route_event_id_idx":              "system1_observation_route_event_idx",
	"99961_browser_profile_name_idx":                            "browser_profile_workspace_name_uidx",
	"99962_browser_instance_name_idx":                           "browser_instance_workspace_name_uidx",
	"99963_browser_lease_one_holder_idx":                        "browser_lease_one_holder_uidx",
	"99973_system1_epoch_open_idx":                              "system1_epoch_open",
	"99964_browser_lease_epoch_idx":                             "browser_lease_instance_epoch_uidx",
	"99964b_browser_gateway_credential_hash_idx":                "browser_gateway_credential_hash_uidx",
	"99964d_browser_profile_member_idx":                         "browser_profile_member_uidx",
	"99964e_browser_profile_agent_idx":                          "browser_profile_agent_uidx",
	"999l_agent_task_queue_task_key_idx":                        "idx_agent_task_queue_task_key",
	"999r_issue_step_watchdog_action_uidx":                      "issue_step_watchdog_action_occurrence_uidx",
	"99zzzz31_task_usage_hour_bucket_idx":                       "idx_task_usage_hour_bucket_provider_model",
	"99zzzz33_agent_task_queue_unacked_stop_release_idx":        "idx_agent_task_queue_unacked_stop_release",
	"99zzzz34_issue_wakeup_pr_checks_finished_idx":              "idx_issue_wakeup_pr_checks_finished",
	"99zzzz35_issue_wakeup_paused_reason_idx":                   "idx_issue_wakeup_paused_reason",
	"99zzzz36_agent_task_queue_issue_agent_created_idx":         "idx_agent_task_queue_issue_agent_created_at",
	"99zzzz38_agent_task_queue_chat_completed_epoch_latest_idx": "idx_agent_task_queue_chat_completed_epoch_latest",
	"99zzzz39_decision_request_human_intent_idx":                "idx_decision_request_human_intent",
	"99zzzz40_inbox_item_active_unread_idx":                     "idx_inbox_item_active_unread",
	"99zzzz41_inbox_item_active_snoozed_idx":                    "idx_inbox_item_active_snoozed",
	"99zzzz42_inbox_item_active_list_idx":                       "idx_inbox_item_active_list",
	"99zzzz86_recovery_claim_open_idx":                          "recovery_claim_open_idx",
	"99zzzz87_agent_task_queue_retry_of_idx":                    "idx_agent_task_queue_retry_of",
	"99zzzz88_agent_task_queue_rerun_of_idx":                    "idx_agent_task_queue_rerun_of",
	"99zzzz24_issue_step_watchdog_action_recovery_monitor_idx":  "issue_step_watchdog_action_recovery_monitor_idx",
	"975_chat_session_chain_root_idx":                           "idx_chat_session_chain_root",
	"999z_decision_backing_lane_uidx":                           "decision_backing_lane_member_topic_uidx",
	"898_issue_workspace_updated_at_idx":                        "idx_issue_workspace_updated_at",
	"899a_issue_search_text_title_grams_idx":                    "idx_issue_search_text_title_grams",
	"999r_merge_queue_intake_removal_uidx":                      "merge_queue_intake_removal_uidx",
	"999s_merge_queue_epoch_key_uidx":                           "merge_queue_epoch_key_uidx",
	"999t_merge_queue_association_active_uidx":                  "merge_queue_association_active_uidx",
	"999u_merge_queue_wait_unmet_uidx":                          "merge_queue_wait_unmet_uidx",
	"999v_merge_queue_pr_close_uidx":                            "merge_queue_pr_close_uidx",
	"999w_merge_queue_enqueue_event_node_uidx":                  "merge_queue_enqueue_event_node_uidx",
	"999x_merge_queue_state_pr_uidx":                            "merge_queue_state_pr_uidx",
	"999l_issue_wakeup_receipt_pr_event_id_idx":                 "idx_issue_wakeup_receipt_pr_event_id",
	"99g_issue_wakeup_receipt_started_pr_event_idx":             "idx_issue_wakeup_receipt_pr_event_id_task",
	"9999969_activity_log_status_moves_idx":                     "idx_activity_log_status_moves",
	"9999971_issue_handoff_operation_created_idx":               "idx_issue_handoff_operation_created",
	"9999975_plugin_guard_metadata_key_installation_index":      "idx_plugin_guard_metadata_key_installation",
	"9999976_plugin_guard_metadata_key_declared_index":          "idx_plugin_guard_metadata_key_declared",
	"9999978_issue_wakeup_receipt_started_legacy_pr_idx":        "idx_issue_wakeup_receipt_started_legacy_pr",
	"9999981_workflow_gate_evaluation_workflow_index":           "idx_workflow_gate_evaluation_workflow_created",
	"9999983_workflow_dispatch_decision_workspace_index":        "idx_workflow_dispatch_decision_workspace_observed",
	"99zzzz27_decision_request_live_intent_idx":                 "idx_decision_request_live_intent",
	"99zzzz28_issue_wakeup_receipt_dirty_mergeability_idx":      "idx_issue_wakeup_receipt_started_dirty_mergeability",
	"910_ask_guard_event_intent_target_index":                   "idx_ask_guard_event_intent_target",
	"911_ask_guard_event_request_index":                         "idx_ask_guard_event_cleared_by_request",
	"915_ask_recovery_notice_event_index":                       "idx_ask_recovery_notice_event",
	"916_ask_recovery_notice_comment_index":                     "idx_ask_recovery_notice_comment",
	"918_ask_repair_root_task_index":                            "idx_ask_repair_root_task",
	"99970_system1_label_labeller_key_idx":                      "system1_label_labeller_key",
	"99991_attachment_revision_chain_idx":                       "attachment_revision_chain_uniq",
	"99996_dm_progress_pending_lineage_created_idx":             "dm_progress_pending_lineage_created_idx",
	"999h_weekly_run_guard_refusal_open_uidx":                   "weekly_run_guard_refusal_open_uidx",
	"999i_weekly_run_guard_allowance_issue_idx":                 "weekly_run_guard_allowance_issue_idx",
	"999j_weekly_run_guard_refusal_action_idx":                  "weekly_run_guard_refusal_action_idx",
	"999k_issue_wakeup_receipt_head_sha_idx":                    "issue_wakeup_receipt_head_sha_idx",
	"99957_review_admission_deferral_key":                       "review_admission_deferral_issue_agent_idx",
	"976_chat_attention_item_one_open_later_idx":                "chat_attention_item_one_open_later_idx",
	"977_chat_attention_item_open_idx":                          "chat_attention_item_open_idx",
	"979_chat_message_client_message_id_idx":                    "chat_message_client_message_id_idx",
	"971_dm_progress_data_incident_follow_kind_idx":             "idx_dm_progress_data_incident_follow_kind",
	"944_decision_wake_event_request_seq_idx":                   "decision_wake_event_request_seq_uidx",
	"945_decision_wake_receipt_event_recipient_idx":             "decision_wake_receipt_event_recipient_uidx",
	"957_agent_task_queue_runtime_active_index":                 "idx_agent_task_queue_runtime_active",
	"955_wecom_install_session_begin_rate_idx":                  "idx_wecom_install_session_begin_rate",
	"954_wecom_install_session_agent_pending_idx":               "idx_wecom_install_session_agent_pending",
	"953_wecom_install_session_request_idx":                     "idx_wecom_install_session_request",
	"952_wecom_install_session_due_idx":                         "idx_wecom_install_session_due",
	"888_issue_search_text_workspace_idx":                       "idx_issue_search_text_workspace",
	"889_comment_search_text_workspace_idx":                     "idx_comment_search_text_workspace",
	"9999979_comment_search_text_workspace_issue_idx":           "idx_comment_search_text_workspace_issue",
	"908_wakeup_decision_request_index":                         "idx_issue_wakeup_decision_request",
	"906_ask_guard_event_operation_key":                         "idx_ask_guard_event_operation_key",
	"865_idx_recovery_claim_workspace_issue":                    "recovery_claim_workspace_issue_idx",
	"864_idx_recovery_claim_failed_task":                        "recovery_claim_failed_task_idx",
	"861_agent_task_event_index":                                "idx_agent_task_event_ws_runtime_at",
	"860_ops_snapshot_ws_bucket_index":                          "idx_ops_snapshot_ws_bucket",
	"815_agent_decision_reliance_instance":                      "agent_decision_reliance_instance_idx",
	"810_agent_decision_events_index":                           "agent_decision_events_idx",
	"811_agent_decision_scope_candidate_gate_index":             "agent_decision_scope_candidate_gate_uidx",
	"747_decision_action_request_index":                         "idx_decision_action_request",
	"787_passkey_assertion_open":                                "uq_passkey_assertion_open",
	"788_passkey_enroll_open":                                   "uq_passkey_enroll_open",
	"789_user_passkey_credential":                               "uq_user_passkey_credential",
	"790_idx_user_passkey_user":                                 "idx_user_passkey_user",
	"792_idx_passkey_event_user":                                "idx_passkey_event_user",
	"735_agent_preset_one_default_uq":                           "agent_preset_one_default_uq",
	"734_agent_preset_agent_name_uq":                            "agent_preset_agent_name_uq",
	"762_run_budget_notice_unique":                              "idx_one_run_budget_notice_per_window",
	"763_run_budget_notice_workspace_index":                     "idx_run_budget_notice_workspace_id",
	"903_run_budget_refusal_unique":                             "idx_one_run_budget_refusal_per_window",
	"805_issue_run_budget_entry_unique":                         "idx_one_issue_run_budget_entry",
	"806_issue_run_budget_entry_workspace_index":                "idx_issue_run_budget_entry_workspace_id",
	"759_issue_pr_event_dedupe_index":                           "idx_issue_pr_event_dedupe",
	"760_issue_pr_event_latest_index":                           "idx_issue_pr_event_latest",
	"770_task_pr_event_capability_index":                        "task_pr_event_capability_task_uidx",
	"772_task_pr_event_delivery_key_index":                      "task_pr_event_delivery_key_uidx",
	"799_decision_topic_index":                                  "idx_chat_session_decision_topic",
	"738_agent_task_process_cleanup_index":                      "idx_agent_task_queue_process_cleanup",
	"749_github_revision_id":                                    "idx_github_webhook_revision_id",
	"750_github_dispatch_revision_key":                          "idx_github_webhook_dispatch_revision_key",
	"728_github_revision_identity":                              "idx_github_webhook_revision_identity",
	"740_github_webhook_dispatch_key":                           "idx_github_webhook_dispatch_key",
	"741_github_webhook_worker_due":                             "idx_github_webhook_worker_due",
	"723_github_webhook_delivery_unique_index":                  "idx_github_webhook_delivery_guid",
	"724_github_webhook_revision_unique_index":                  "idx_github_webhook_revision_key",
	"704_workflow_webhook_endpoint_name_index":                  "workflow_webhook_endpoint_workflow_name_uidx",
	"705_workflow_webhook_nonce_seen_index":                     "workflow_webhook_nonce_endpoint_seen_idx",
	"706_workflow_webhook_event_ref_index":                      "workflow_webhook_event_ref_uidx",
	"707_workflow_webhook_event_issue_index":                    "workflow_webhook_event_endpoint_issue_idx",
	"702_chat_wakeup_pending_index":                             "idx_chat_wakeup_pending",
	"802_idx_run_capability_grant_issue":                        "idx_run_capability_grant_issue",
	"849_idx_provider_failure_recovery_wakeup":                  "provider_failure_recovery_wakeup_idx",
	"868_host_sample_key_idx":                                   "host_sample_key_idx",
	"876_chat_task_supplement_task_status_idx":                  "chat_task_supplement_task_status_idx",
	"797_chat_wakeup_fired_task_index":                          "idx_chat_wakeup_fired_task",
	"695_issue_relations_description_trgm_index":                "idx_issue_description_trgm",
	"696_issue_relations_comment_content_trgm_index":            "idx_comment_content_trgm",
	"621_chat_fork_operation_index":                             "chat_session_fork_operation_idx",
	"628_notification_channel_preference_index":                 "notification_channel_preference_key_uidx",
	"651_inbox_item_dedupe_index":                               "idx_inbox_item_dedupe_unread",
	"652_inbox_item_updated_listing_index":                      "idx_inbox_item_active_updated",
	"841_push_subscription_endpoint_index":                      "push_subscription_endpoint_uidx",
	"842_push_subscription_user_index":                          "push_subscription_user_idx",
	"844_push_delivery_key_index":                               "push_delivery_record_subscription_uidx",
	"845_push_delivery_due_index":                               "push_delivery_due_idx",
	"615_decision_request_comment_v2_index":                     "comment_decision_request_kind_v2_uidx",
	"598_decision_request_id_index":                             "decision_request_id_uidx",
	"599_decision_intent_id_index":                              "decision_intent_id_uidx",
	"601_decision_answer_id_index":                              "decision_answer_id_uidx",
	"602_decision_target_identity_index":                        "decision_intent_target_uidx",
	"603_decision_live_answer_index":                            "decision_answer_live_uidx",
	"604_decision_open_intent_index":                            "decision_intent_open_task_uidx",
	"605_decision_answer_comment_index":                         "comment_decision_answer_kind_uidx",
	"606_decision_request_comment_index":                        "comment_decision_request_kind_uidx",
	"607_decision_answer_messages_index":                        "decision_answer_messages_idx",
	"608_decision_request_scope_index":                          "decision_request_scope_idx",
	"609_decision_worker_lease_name_index":                      "decision_worker_lease_name_uidx",
	"610_decision_class_change_request_index":                   "decision_class_change_request_idx",
	"611_decision_answer_request_index":                         "decision_answer_request_idx",
	"629_chat_session_title_trgm_index":                         "idx_chat_session_title_trgm",
	"571_search_index_change_changed_at_index":                  "idx_search_index_change_changed_at",
	"570_search_index_change_workspace_index":                   "idx_search_index_change_workspace_xid",
	"560_agent_task_history_page_index":                         "idx_agent_task_queue_history_page",
	"572_governance_budget_window_overlap_idx":                  "governance_budget_window_overlap_idx",
	"573_governance_budget_reservation_open_window_idx":         "governance_budget_reservation_open_window_idx",
	"99zz41_chat_submission_receipt_key":                        "uq_chat_submission_receipt_key",
	"99zz42_chat_submission_receipt_workspace":                  "idx_chat_submission_receipt_workspace",
	"99zz38_task_context_receipt_issue_idx":                     "idx_task_context_receipt_issue",
	"99zz37_task_context_receipt_workspace_idx":                 "idx_task_context_receipt_workspace",
	"99zz35_project_subscriber_user_idx":                        "idx_project_subscriber_workspace_user",
	"99zz32_issue_member_creator_index":                         "idx_issue_workspace_member_creator",
	"99zz31_issue_requester_index":                              "idx_issue_workspace_requester",
	"99zz29_issue_environment_config_issue_idx":                 "idx_issue_environment_config_issue",
	"99zz28_issue_environment_command_logs_idx":                 "idx_issue_environment_command_logs",
	"99zz27_issue_environment_command_issue_idx":                "idx_issue_environment_command_issue",
	"99zz26_issue_environment_command_pending_idx":              "idx_issue_environment_command_pending",
	"99zz22_issue_environment_issue_idx":                        "idx_issue_environment_issue",
	"99zz21_issue_environment_task_key_idx":                     "uq_issue_environment_task_key",
	"99zz19_project_member_user_idx":                            "idx_project_member_workspace_user",
	"99zz15_app_action_request_chat_idx":                        "idx_app_action_request_chat",
	"99zz14_app_tool_call_issue_idx":                            "idx_app_tool_call_issue",
	"99zz13_app_action_request_task_idx":                        "idx_app_action_request_task",
	"99zz12_app_tool_call_workspace_idx":                        "idx_app_tool_call_workspace",
	"99zz11_app_action_request_pending_idx":                     "idx_app_action_request_pending",
	"99zz10_app_action_request_issue_idx":                       "idx_app_action_request_issue",
	"99zz09_app_action_rule_scope_idx":                          "idx_app_action_rule_scope",
	"99zz08_agent_app_workspace_toolkit_idx":                    "idx_agent_app_workspace_toolkit",
	"99zz07_agent_app_agent_toolkit_idx":                        "idx_agent_app_agent_toolkit",
	"99zz06_workspace_composio_connection_status_idx":           "idx_workspace_composio_connection_status",
	"99zz05_workspace_composio_connection_account_idx":          "idx_workspace_composio_connection_account",
	"99zzz93_agent_task_queue_doc_idx":                          "idx_agent_task_queue_doc",
	"99zzz89_app_tool_call_quota_period_scope_idx":              "uq_app_tool_call_quota_period_scope",
	"99zzz91_app_tool_call_workspace_metered_idx":               "idx_app_tool_call_workspace_metered",
	"99zzz76_task_usage_hourly_squad_uq_idx":                    "uq_task_usage_hourly_squad_key_idx",
	"99zzz77_task_usage_hourly_dirty_squad_uq_idx":              "uq_task_usage_hourly_dirty_squad_key_idx",
	"99zzz78_task_usage_hourly_workspace_squad_idx":             "idx_task_usage_hourly_workspace_squad_time",
	"99zzz84_issue_blocker_unique":                              "issue_blocker_unique",
	"99zzz85_issue_blocker_reverse":                             "issue_blocker_reverse",
	"99zzz73_comment_idempotency_receipt_key":                   "uq_comment_idempotency_receipt_key",
	"99zzz74_comment_idempotency_receipt_created":               "idx_comment_idempotency_receipt_created",
	"99zzz69_remote_app_connection_workspace_idx":               "uq_remote_app_connection_owner_ws",
	"99zzz60_remote_app_oauth_client_idx":                       "uq_remote_app_oauth_client_app_redirect",
	"99zzz61_remote_app_connection_owner_idx":                   "uq_remote_app_connection_owner",
	"99zzz16_chat_wakeup_due_idx":                               "idx_chat_wakeup_due",
	"99zzz17_chat_wakeup_session_idx":                           "idx_chat_wakeup_session",
	"99zzz18_chat_wakeup_requester_idx":                         "idx_chat_wakeup_requester",
	"99zzz20_entitlement_limit_overage_scope_idx":               "uq_entitlement_limit_overage_scope",
	"99zzz22_project_folder_name_idx":                           "uq_project_folder_workspace_name",
	"99zzz24_entitlement_feature_attempt_scope_idx":             "uq_entitlement_feature_attempt_scope",
	"99zzz26_doc_folder_pkey_index":                             "doc_folder_pkey_idx",
	"99zzz28_doc_pkey_index":                                    "doc_pkey_idx",
	"99zzz30_doc_version_pkey_index":                            "doc_version_pkey_idx",
	"99zzz32_doc_folder_workspace_idx":                          "doc_folder_workspace_idx",
	"99zzz33_doc_workspace_idx":                                 "doc_workspace_idx",
	"99zzz34_doc_version_workspace_idx":                         "doc_version_workspace_idx",
	"99zzz36_inbox_item_active_shown_idx":                       "idx_inbox_active_shown",
	"99zzz38_autopilot_run_idempotency_key_idx":                 "uq_autopilot_run_idempotency_key",
	"99zzz41_member_search_access_pkey_index":                   "member_search_access_pkey_idx",
	"99zzz44_doc_comment_pkey_index":                            "doc_comment_pkey_idx",
	"99zzz46_doc_comment_doc_idx":                               "doc_comment_doc_idx",
	"99zzz47_doc_comment_workspace_idx":                         "doc_comment_workspace_idx",
	"99zzz48_attachment_workspace_size_idx":                     "idx_attachment_workspace_size",
	"99zzz52_dashboard_range_view_scope_idx":                    "uq_dashboard_range_view_scope",
	"99zzz54_doc_collab_state_pkey_index":                       "doc_collab_state_pkey_idx",
	"99zzz56_doc_revision_pkey_index":                           "doc_revision_pkey_idx",
	"99zzz64_issue_description_collab_state_pkey_index":         "issue_description_collab_state_pkey_idx",
	"99zzz66_issue_description_revision_pkey_index":             "issue_description_collab_revision_pkey_idx",
	"99zzz11_weixin_account_state_unique_index":                 "weixin_account_state_pkey",
	"99zzz09_weixin_login_session_unique_index":                 "weixin_login_session_pkey",
	"99zzz06_weixin_login_expiry_idx":                           "weixin_login_expiry_idx",
	"99zzz02_chat_task_supplement_message":                      "uq_chat_task_supplement_message",
	"99zzz03_chat_task_supplement_task":                         "idx_chat_task_supplement_task",
	"99zzz04_chat_task_supplement_workspace":                    "idx_chat_task_supplement_workspace",
	"99zzzz02_verification_code_lockout_email_idx":              "uq_verification_code_lockout_email",
	"99zzzz09_account_deletion_user_idx":                        "uq_account_deletion_user",
	"99zzzz10_account_deletion_due_idx":                         "idx_account_deletion_due",
	"99zzzz11_agent_task_queue_cancelled_by_idx":                "idx_agent_task_queue_cancelled_by",
	"99zzzz14_task_token_user_idx":                              "idx_task_token_user",
	"99zzzz15_daemon_token_owner_idx":                           "idx_daemon_token_owner",
	"99zzzz16_cloud_agent_connection_owner_idx":                 "idx_cloud_agent_connection_owner",
	"99zzzz17_issue_unread_user_idx":                            "idx_issue_unread_user",
	"99zzzz18_pinned_item_user_idx":                             "idx_pinned_item_user",
	"99zzzz19_notification_preference_user_idx":                 "idx_notification_preference_user",
	"99zzzz20_member_search_access_user_idx":                    "idx_member_search_access_user",
	"99zzzz21_plugin_storage_user_scope_idx":                    "idx_plugin_storage_user_scope",
	"99zzzz22_chat_pinned_agent_user_idx":                       "idx_chat_pinned_agent_user",
	"99zzzz45_comment_issue_pinned_idx":                         "comment_issue_pinned_idx",
	"99zzzz49_project_folder_parent_name_idx":                   "uq_project_folder_parent_name",
	"99zzzz52_issue_notify_cursor_pending_idx":                  "idx_issue_notify_cursor_pending_since",
	"99zzzz53_issue_notify_cursor_workspace_idx":                "idx_issue_notify_cursor_workspace_id",
	"99zzzz85_issue_wip_owner_idx":                              "idx_issue_wip_owner",
	"99zzzz82_mcp_call_log_user_idx":                            "idx_mcp_call_log_user",
	"99zzzz81_mcp_oauth_grant_user_id_idx":                      "idx_mcp_oauth_grant_user_id",
	"99zzzz80_mcp_oauth_token_user_idx":                         "idx_mcp_oauth_token_user",
	"99zzzz79_mcp_oauth_auth_code_user_idx":                     "idx_mcp_oauth_auth_code_user",
	"99zzzz78_mcp_oauth_auth_code_workspace_idx":                "idx_mcp_oauth_auth_code_workspace",
	"99zzzz77_personal_access_token_workspace_idx":              "idx_personal_access_token_workspace",
	"99zzzz76_mcp_call_log_ws_created_idx":                      "idx_mcp_call_log_ws_created",
	"99zzzz75_mcp_call_log_created_at_idx":                      "idx_mcp_call_log_created_at",
	"99zzzz74_mcp_call_log_ws_user_created_idx":                 "idx_mcp_call_log_ws_user_created",
	"99zzzz71_mcp_oauth_auth_code_expires_idx":                  "idx_mcp_oauth_auth_code_expires",
	"99zzzz70_mcp_oauth_token_workspace_idx":                    "idx_mcp_oauth_token_workspace",
	"99zzzz69_mcp_oauth_grant_workspace_idx":                    "idx_mcp_oauth_grant_workspace",
	"99zzzz68_mcp_oauth_grant_user_idx":                         "idx_mcp_oauth_grant_user",
	"99zzzz67_mcp_oauth_token_grant_idx":                        "idx_mcp_oauth_token_grant",
	"99zzzz66_mcp_oauth_token_hash_idx":                         "uq_mcp_oauth_token_hash",
	"99zzzz62_doc_folder_owner_idx":                             "doc_folder_owner_private_idx",
	"99zzzz61_doc_owner_idx":                                    "doc_owner_private_idx",
	"99zzzz58_agent_task_queue_agent_active_index":              "idx_agent_task_queue_agent_active",
	"99zzzzb1_cli_login_code_consumed_idx":                      "idx_cli_login_code_consumed",
	"99zzzzb0_cli_login_code_unredeemed_expires_idx":            "idx_cli_login_code_unredeemed_expires",
	"99zzzza9_cli_login_code_user_idx":                          "idx_cli_login_code_user",
	"99zzzza8_cli_login_code_challenge_idx":                     "idx_cli_login_code_challenge",
	"99zzzza4_agent_active_name_unique_idx":                     "agent_workspace_active_name_unique",
	"99zzzza3_github_pr_check_run_incomplete_idx":               "idx_github_pull_request_check_run_incomplete",
	"99zzzza2_github_pr_open_draft_idx":                         "idx_github_pull_request_open_draft",
	"99zzzza0_issue_wakeup_pr_conflicts_index":                  "idx_issue_wakeup_pr_conflicts_issue",
	"535_github_pr_address_index":                               "idx_github_pull_request_pr_owner_repo",
	"539_task_supplement_request_index":                         "task_supplement_task_request_uidx",
	"540_task_supplement_capability_index":                      "task_supplement_capability_task_uidx",
	"541_task_supplement_comment_index":                         "task_supplement_comment_uidx",
	"546_issue_pr_automation_workspace_index":                   "idx_issue_pr_automation_workspace",
	"547_issue_pull_request_exclusion_workspace_index":          "idx_issue_pull_request_exclusion_workspace",
	"548_task_supplement_comment_task_index":                    "task_supplement_comment_task_uidx",
	"658_issue_workflow_pkey_index":                             "issue_workflow_pkey_uidx",
	"660_issue_workflow_workspace_name_index":                   "idx_issue_workflow_workspace_name",
	"665_issue_workflow_default_index":                          "idx_issue_workflow_workspace_default",
	"677_issue_workflow_override_index":                         "idx_issue_workflow_override",
	"851_comment_supersession_issue_index":                      "idx_comment_supersession_issue",
	"700_comment_trigger_rate_limit_unique_index":               "comment_trigger_rate_limit_issue_agent_uidx",
	"675_issue_ci_advance_index":                                "idx_issue_ci_advance_issue_head",
	"562_wakeup_expiry_index":                                   "issue_wakeup_expiry_idx",
	"564_wakeup_system_rule_index":                              "issue_wakeup_system_rule_idx",
	"567_issue_child_event_id":                                  "issue_child_event_id_idx",
	"568_issue_child_event_pending":                             "issue_child_event_pending_idx",
	"579_pr_wakeup_event_identity_index":                        "issue_wakeup_pr_event_identity_idx",
	"582_wakeup_definition_identity_index":                      "issue_wakeup_definition_identity_idx",
	"584_wakeup_default_scope_index":                            "issue_wakeup_default_scope_idx",
	"586_wakeup_aggregate_budget_identity_index":                "wakeup_aggregate_budget_identity_idx",
	"587_wakeup_aggregate_reservation_identity_index":           "wakeup_aggregate_reservation_identity_idx",
	"588_wakeup_aggregate_reservation_window_index":             "wakeup_aggregate_reservation_window_idx",
	"589_wakeup_aggregate_blocked_index":                        "issue_wakeup_aggregate_blocked_idx",
	"923_dm_progress_follow_issue_lineage_idx":                  "idx_dm_progress_follow_issue_lineage",
	"924_dm_progress_follow_lineage_idx":                        "idx_dm_progress_follow_lineage",
	"933_issue_wakeup_followup_uidx":                            "issue_wakeup_followup_instance_uidx",
	"591_wakeup_aggregate_reservation_age_index":                "wakeup_aggregate_reservation_age_idx",
	"632_wakeup_scoped_event_id_index":                          "wakeup_scoped_event_id_idx",
	"633_wakeup_scoped_event_pending_index":                     "wakeup_scoped_event_pending_idx",
	"634_wakeup_scoped_event_handled_index":                     "wakeup_scoped_event_handled_idx",
	"635_wakeup_scoped_event_issue_index":                       "wakeup_scoped_event_issue_idx",
	"641_wakeup_definition_sweep_index":                         "issue_wakeup_definition_sweep_idx",
	"642_issue_project_keyset_index":                            "idx_issue_project_id_keyset",
	"643_wakeup_capacity_held_index":                            "issue_wakeup_capacity_held_idx",
	"644_wakeup_scoped_event_delayed_index":                     "wakeup_scoped_event_delayed_idx",
	"558_governance_budget_reservation_attempt_obligation_uidx": "governance_budget_reservation_attempt_obligation_uidx",
	"557_governance_budget_outbox_due_idx":                      "governance_budget_outbox_due_idx",
	"556_governance_budget_reservation_root_window_idx":         "governance_budget_reservation_root_window_idx",
	"555_governance_budget_reservation_receipt_idx":             "governance_budget_reservation_receipt_uidx",
	"566_channel_typing_reaction_id_idx":                        "channel_typing_reaction_id_idx",
	"567_channel_typing_reaction_retry_idx":                     "channel_typing_reaction_retry_idx",
	"568_channel_typing_reaction_gc_idx":                        "channel_typing_reaction_gc_idx",
	"570_channel_typing_quota_idx":                              "channel_typing_reaction_quota_idx",
	"571_channel_typing_expiry_idx":                             "channel_typing_reaction_expiry_idx",
	"572_channel_typing_abandoned_idx":                          "channel_typing_reaction_abandoned_idx",
	"510_wakeup_id":                                             "issue_wakeup_id_idx",
	"511_wakeup_issue":                                          "issue_wakeup_issue_idx",
	"512_wakeup_due":                                            "issue_wakeup_due_idx",
	"513_wakeup_receipt_id":                                     "issue_wakeup_receipt_id_idx",
	"514_wakeup_receipt_key":                                    "issue_wakeup_receipt_key_idx",
	"515_wakeup_receipt_pending":                                "issue_wakeup_receipt_pending_idx",
	"519_wakeup_event_issue":                                    "idx_wakeup_event_issue",
	"521_wakeup_workspace_summary":                              "idx_wakeup_workspace_enabled",
	"522_wakeup_run_lookup":                                     "agent_task_wakeup_lookup_idx",
	"524_wakeup_workspace_history":                              "issue_wakeup_workspace_history_idx",
	"525_wakeup_active_runs":                                    "agent_task_wakeup_active_idx",
	"526_wakeup_terminal_runs":                                  "agent_task_wakeup_terminal_idx",
	"527_wakeup_receipt_expiry":                                 "issue_wakeup_receipt_expiry_idx",
	"529_wakeup_pending_event":                                  "issue_wakeup_pending_event_idx",
	"503_channel_reply_delivery_turn_index":                     "idx_channel_reply_delivery_turn",
	"504_channel_reply_delivery_installation_index":             "idx_channel_reply_delivery_installation",
	"505_channel_reply_delivery_binding_index":                  "idx_channel_reply_delivery_binding",
	"495_issue_to_label_label_id_index":                         "issue_to_label_label_idx",
	"496_chat_session_agent_id_index":                           "idx_chat_session_agent_id",
	"497_agent_task_queue_delegated_failure_evidence_index":     "idx_agent_task_queue_delegated_failure_evidence",
	"498_chat_session_runtime_id_index":                         "idx_chat_session_runtime_id",
	"486_maintenance_job_id_index":                              "idx_maintenance_job_id",
	"487_maintenance_job_idempotency_index":                     "idx_maintenance_job_idempotency",
	"488_maintenance_job_active_index":                          "idx_maintenance_job_active",
	"680_cloud_agent_connection_provider_index":                 "cloud_agent_connection_provider_index",
	"683_member_delegation_day_unique_index":                    "member_delegation_day_user_date_uidx",
	"712_github_workflow_run_identity_index":                    "github_workflow_run_identity_uidx",
	"713_github_workflow_run_head_sha_index":                    "github_workflow_run_head_sha_idx",
	"714_github_workflow_run_updated_at_index":                  "github_workflow_run_updated_at_idx",
	"716_github_workflow_job_identity_index":                    "github_workflow_job_identity_uidx",
	"717_github_workflow_job_run_attempt_index":                 "github_workflow_job_run_attempt_idx",
	"718_github_workflow_job_updated_at_index":                  "github_workflow_job_updated_at_idx",
	"949_issue_unread_unique_index":                             "issue_unread_workspace_user_issue_uidx",
	"035_task_queue_issue_id_index":                             "idx_agent_task_queue_issue_id",
	"067_task_queue_claim_candidate_index":                      "idx_agent_task_queue_claim_candidates",
	"074_task_usage_updated_at_index":                           "idx_task_usage_updated_at",
	"075_task_usage_created_at_index":                           "idx_task_usage_created_at",
	"078_task_usage_created_at_legacy_index":                    "idx_task_usage_created_at_legacy",
	"080_agent_task_queue_queued_index":                         "idx_agent_task_queue_queued_created_at",
	"106_member_user_workspace_index":                           "idx_member_user_workspace",
	"114_agent_task_queue_running_started_at_index":             "idx_agent_task_queue_running_started_at",
	"115_agent_runtime_last_seen_at_index":                      "idx_agent_runtime_last_seen_at",
	"119_user_created_at_index":                                 "idx_user_created_at",
	"125_agent_task_queue_dispatched_prepare_index":             "idx_agent_task_queue_dispatched_prepare",
	"135_comment_workspace_index":                               "idx_comment_workspace",
	"138_issue_title_trgm_index":                                "idx_issue_title_trgm",
	"139_issue_description_trgm_index":                          "idx_issue_description_trgm",
	"140_comment_content_trgm_index":                            "idx_comment_content_trgm",
	"141_project_title_trgm_index":                              "idx_project_title_trgm",
	"142_project_description_trgm_index":                        "idx_project_description_trgm",
	"143_agent_task_queue_chat_pending_v2":                      "idx_agent_task_queue_chat_pending_v2",
	"153_chat_pinned_agent_user_ws_index":                       "idx_chat_pinned_agent_user_ws",
	"156_chat_session_pinned_index":                             "idx_chat_session_pinned",
	"160_chat_message_input_owner_index":                        "idx_chat_message_input_owner",
	"165_attachment_task_id_index":                              "idx_attachment_task",
	"167_resource_label_namespace_index":                        "issue_label_workspace_type_name_lower_idx",
	"168_resource_label_type_index":                             "issue_label_workspace_type_idx",
	"169_agent_label_lookup_index":                              "agent_to_label_label_idx",
	"170_skill_label_lookup_index":                              "skill_to_label_label_idx",
	"172_agent_system_identity_index":                           "agent_system_identity_unique",
	"177_autopilot_run_webhook_delivery_index":                  "uq_autopilot_run_webhook_delivery",
	"178_webhook_delivery_queue_index":                          "idx_webhook_delivery_queue",
	"181_task_chat_finalize_deferred_index":                     "idx_task_chat_finalize_deferred",
	"183_chat_draft_restore_index":                              "idx_chat_draft_restore_session",
	"187_autopilot_rule_version_index":                          "idx_autopilot_rule_version_active",
	"192_issue_properties_gin_index":                            "idx_issue_properties_gin",
	"194_issue_property_workspace_name_index":                   "idx_issue_property_ws_name",
	"195_issue_property_workspace_index":                        "idx_issue_property_workspace",
	"200_inbox_archived_listing_index":                          "idx_inbox_recipient_archived_created",
	"201_inbox_active_by_issue_index":                           "idx_inbox_active_by_issue",
	"203_issue_workspace_assignee_index":                        "idx_issue_workspace_assignee",
	"204_issue_workspace_parent_index":                          "idx_issue_workspace_parent",
	"205_issue_workspace_position_index":                        "idx_issue_workspace_position",
	"208_client_usage_daily_unique_index":                       "client_usage_daily_identity_date_uidx",
	"210_client_usage_daily_query_index":                        "client_usage_daily_activity_client_user_idx",
	"211_client_usage_daily_workspace_index":                    "client_usage_daily_workspace_idx",
	"215_chat_session_project_index":                            "idx_chat_session_project",
	"217_vcs_connection_workspace_index":                        "idx_vcs_connection_workspace",
	"218_vcs_pull_request_workspace_index":                      "idx_vcs_pull_request_workspace",
	"219_vcs_pull_request_connection_index":                     "idx_vcs_pull_request_connection",
	"220_issue_vcs_pull_request_pr_index":                       "idx_issue_vcs_pull_request_pr",
	"221_vcs_commit_status_lookup_index":                        "idx_vcs_commit_status_lookup",
	"223_github_pr_check_run_pr_ordinal_index":                  "github_pull_request_check_run_pr_ordinal_idx",
	"228_channel_media_pending_object_key_index":                "channel_media_pending_object_storage_key_uidx",
	"230_channel_media_pending_object_claim_index":              "idx_channel_media_pending_object_claim",
	"231_agent_task_queue_terminal_completed_at_index":          "idx_agent_task_queue_terminal_completed_at",
	"232_channel_media_pending_object_due_index":                "idx_channel_media_pending_object_due",
	"233_agent_task_queue_agent_terminal_latest_index":          "idx_agent_task_queue_agent_terminal_latest",
	"238_quick_action_workspace_index":                          "idx_quick_action_workspace_status_usage",
	"241_comment_parent_lookup_index":                           "idx_comment_workspace_issue_parent",
	"244_issue_dependency_issue_index":                          "idx_issue_dependency_issue_id",
	"245_issue_dependency_depends_on_index":                     "idx_issue_dependency_depends_on_issue_id",
	"246_inbox_item_issue_index":                                "idx_inbox_item_issue_id",
	"247_comment_parent_index":                                  "idx_comment_parent_id",
	"248_agent_task_trigger_comment_index":                      "idx_agent_task_queue_trigger_comment_id",
	"255_agent_task_queue_chat_pending_deferred_v3":             "idx_agent_task_queue_chat_pending_v3",
	"257_agent_task_queue_channel_media_pending_unique_v2":      "idx_one_pending_task_per_issue_agent_v2",
	"261_agent_task_queue_terminal_completed_at_v2":             "idx_agent_task_queue_terminal_completed_at_v2",
	"266_issue_view_owner_index":                                "idx_issue_view_owner",
	"267_issue_view_shared_index":                               "idx_issue_view_shared",
	"273_agent_task_queue_runtime_id_index":                     "idx_agent_task_queue_runtime_id",
	"274_task_token_workspace_id_index":                         "idx_task_token_workspace_id",
	"275_task_token_agent_id_index":                             "idx_task_token_agent_id",
	"276_chat_draft_restore_task_id_index":                      "idx_chat_draft_restore_task_id",
	"277_autopilot_run_task_id_index":                           "idx_autopilot_run_task_id",
	"278_agent_task_queue_agent_id_keyset_index":                "idx_agent_task_queue_agent_id_keyset",
	"279_agent_task_queue_issue_id_keyset_index":                "idx_agent_task_queue_issue_id_keyset",
	"281_agent_workspace_id_keyset_index":                       "idx_agent_workspace_id_keyset",
	"282_issue_workspace_id_keyset_index":                       "idx_issue_workspace_id_keyset",
	"283_agent_runtime_workspace_id_keyset_index":               "idx_agent_runtime_workspace_id_keyset",
	"286_plugin_identity_key_index":                             "idx_plugin_identity_key",
	"287_plugin_release_version_index":                          "idx_plugin_release_version",
	"288_plugin_installation_workspace_plugin_index":            "idx_plugin_installation_workspace_plugin_active",
	"289_plugin_contribution_key_index":                         "idx_plugin_contribution_release_key",
	"290_plugin_contribution_ordinal_index":                     "idx_plugin_contribution_release_ordinal",
	"291_plugin_grant_revision_index":                           "idx_plugin_grant_revision",
	"292_plugin_binding_revision_index":                         "idx_plugin_binding_revision",
	"293_plugin_installation_workspace_index":                   "idx_plugin_installation_workspace",
	"295_plugin_artifact_file_index":                            "idx_plugin_artifact_file_release_path",
	"296_plugin_snapshot_revision_index":                        "idx_plugin_snapshot_workspace_revision",
	"297_plugin_execution_task_index":                           "idx_plugin_execution_manifest_task",
	"298_plugin_health_index":                                   "idx_plugin_health_installation_observed",
	"299_agent_task_plugin_manifest_index":                      "idx_agent_task_plugin_execution_manifest",
	"305_dingtalk_group_route_installation_conversation_unique": "idx_dingtalk_group_route_installation_conversation",
	"306_dingtalk_group_route_workspace_index":                  "idx_dingtalk_group_route_workspace",
	"307_dingtalk_group_route_id_unique":                        "idx_dingtalk_group_route_id_unique",
	"384_create_dingtalk_group_presence_identity_index":         "idx_dingtalk_group_presence_installation_conversation",
	"385_create_dingtalk_group_presence_activity_index":         "idx_dingtalk_group_presence_workspace_activity",
	"388_create_dingtalk_bot_identity_installation_index":       "idx_dingtalk_bot_identity_installation",
	"309_agent_runtime_id_index":                                "idx_agent_runtime_id",
	"311_plugin_identity_scoped_key_index":                      "idx_plugin_identity_scoped_key",
	"316_workspace_mcp_server_name_unique":                      "idx_workspace_mcp_server_workspace_name",
	"317_agent_mcp_server_server_index":                         "idx_agent_mcp_server_server",
	"320_plugin_installation_config_revision_index":             "idx_plugin_installation_config_contribution_revision",
	"321_plugin_installation_config_workspace_index":            "idx_plugin_installation_config_workspace",
	"322_plugin_remote_mcp_secret_revision_index":               "idx_plugin_remote_mcp_secret_revision",
	"323_plugin_remote_mcp_secret_workspace_index":              "idx_plugin_remote_mcp_secret_workspace",
	"324_plugin_remote_mcp_one_active_secret_index":             "idx_plugin_remote_mcp_one_active_secret",
	"326_plugin_remote_mcp_oauth_state_expiry_index":            "plugin_remote_mcp_oauth_state_expiry_idx",
	"328_workspace_share_link_id_uidx":                          "workspace_share_link_pkey_uidx",
	"330_workspace_share_link_active_ws_uidx":                   "workspace_share_link_active_ws_uidx",
	"331_workspace_share_link_code_uidx":                        "workspace_share_link_code_uidx",
	"333_issue_status_pkey_index":                               "issue_status_pkey_uidx",
	"335_issue_status_workspace_key_index":                      "idx_issue_status_workspace_key",
	"336_issue_status_workspace_name_index":                     "idx_issue_status_workspace_name_active",
	"343_comment_delegated_failure_pending_index":               "idx_comment_delegated_failure_pending",
	"345_plugin_installation_workspace_key_index":               "idx_plugin_installation_workspace_key",
	"346_plugin_storage_scope_key_index":                        "idx_plugin_storage_scope_key",
	"347_plugin_secret_installation_key_index":                  "idx_plugin_secret_installation_key",
	"349_agent_task_queue_chat_terminal_resume_index":           "idx_agent_task_queue_chat_terminal_resume",
	"350_agent_task_queue_chat_retired_session_index":           "idx_agent_task_queue_chat_retired_session",
	"353_autopilot_quota_period_scope_index":                    "uq_autopilot_quota_period_scope",
	"354_autopilot_quota_reservation_id_index":                  "autopilot_quota_reservation_pkey_uidx",
	"355_autopilot_quota_reservation_key_index":                 "uq_autopilot_quota_reservation_key",
	"356_autopilot_run_quota_reservation_index":                 "uq_autopilot_run_quota_reservation",
	"357_webhook_delivery_replay_idempotency_index":             "uq_webhook_delivery_replay_idempotency",
	"358_autopilot_quota_reservation_state_index":               "idx_autopilot_quota_reservation_state",
	"361_issue_last_activity_index":                             "idx_issue_workspace_last_activity",
	"363_plugin_invocation_installation_index":                  "idx_plugin_invocation_installation_created",
	"364_plugin_invocation_created_at_index":                    "idx_plugin_invocation_created_at",
	"378_channel_chat_context_generation_key":                   "channel_chat_context_generation_session_revision_idx",
	"390_agent_task_queue_dispatched_reclaim_v2_index":          "idx_agent_task_queue_dispatched_reclaim_v2",
	"393_plugin_package_workspace_key_index":                    "idx_plugin_package_workspace_key",
	"394_plugin_package_version_unique_index":                   "idx_plugin_package_version_unique",
	"395_plugin_package_version_package_index":                  "idx_plugin_package_version_package",
	"396_plugin_package_file_path_index":                        "idx_plugin_package_file_path",
	"397_plugin_installation_package_version_index":             "idx_plugin_installation_package_version",
	"398_issue_workspace_status_position_index":                 "idx_issue_workspace_status_position",
	"400_plugin_hook_schedule_installation_key_index":           "idx_plugin_hook_schedule_installation_key",
	"401_plugin_hook_schedule_enabled_index":                    "idx_plugin_hook_schedule_enabled",
	"408_issue_source_context_id_index":                         "idx_issue_source_context_id",
	"409_issue_source_context_issue_index":                      "idx_issue_source_context_issue",
	"410_issue_source_context_origin_task_index":                "idx_issue_source_context_origin_task",
	"411_attachment_source_context_index":                       "idx_attachment_source_context",
	"412_issue_source_context_object_intent_key_index":          "idx_issue_source_context_object_intent_key",
	"413_issue_source_context_object_intent_due_index":          "idx_issue_source_context_object_intent_due",
	"414_issue_source_context_object_intent_context_index":      "idx_issue_source_context_object_intent_context",
	"416_seat_capacity_operation_token_index":                   "idx_seat_capacity_outbox_operation_token",
	"418_seat_capacity_due_index":                               "idx_seat_capacity_outbox_due",
	"419_seat_capacity_share_join_index":                        "idx_seat_capacity_outbox_share_join",
	"421_channel_chat_active_route_index":                       "idx_channel_chat_session_binding_active_route",
	"423_channel_task_delivery_pkey_index":                      "channel_task_delivery_pkey",
	"426_channel_outbound_message_id_index":                     "idx_channel_outbound_message_id",
	"428_channel_task_delivery_binding_index":                   "idx_channel_task_delivery_binding",
	"429_channel_task_delivery_installation_index":              "idx_channel_task_delivery_installation",
	"430_channel_outbound_message_binding_index":                "idx_channel_outbound_message_binding_route",
	"438_agent_runtime_online_last_seen_index":                  "idx_agent_runtime_online_last_seen",
	"439_agent_runtime_offline_last_seen_index":                 "idx_agent_runtime_offline_last_seen",
	"440_github_pr_head_sha_index":                              "idx_github_pull_request_head_sha",
	"443_issue_project_status_index":                            "idx_issue_project_status",
	"445_comment_delegated_failure_unsettled_index":             "idx_comment_delegated_failure_unsettled",
	"446_issue_properties_bigm_index":                           "idx_issue_properties_bigm",
	"452_agent_task_pending_thread_unique":                      "idx_one_pending_task_per_issue_agent_thread",
	"459_chat_message_assistant_task_index":                     "idx_chat_message_assistant_task",
	"460_agent_task_queue_autopilot_run_created_at_index":       "idx_agent_task_queue_autopilot_run_created_at",
	"465_agent_task_queue_chat_with_session_index":              "idx_agent_task_queue_chat_with_session_created_at",
	"466_activity_log_member_assignee_frequency_index":          "idx_activity_log_member_assignee_frequency",
	"472_agent_task_queue_chat_session_index":                   "idx_agent_task_queue_chat_session",
	"474_dingtalk_bot_identity_workspace_index":                 "idx_dingtalk_bot_identity_workspace",
	"480_instance_telemetry_state_singleton_index":              "instance_telemetry_state_singleton_uidx",
	"482_agent_task_queue_telemetry_started_index":              "idx_agent_task_queue_telemetry_started",
	"484_issue_triage_state_index":                              "idx_issue_triage_state",
	"501_protocol_lint_run_checked_at_idx":                      "idx_protocol_lint_run_checked_at",
	"503_issue_checkpoint_owner_uidx":                           "uq_issue_checkpoint_owner",
	"505_github_merge_announcement_identity_uidx":               "uq_github_merge_announcement_identity",
	"506_github_merge_announcement_pending_idx":                 "idx_github_merge_announcement_pending_claim",
	"508_agent_task_rerun_lineage_unique":                       "idx_one_live_rerun_per_source_task_actor",
	"510_stage_completion_wake_unique":                          "idx_one_wake_per_parent_stage_generation",
	"511_stage_generation_workspace_index":                      "idx_stage_generation_workspace_id",
	"512_stage_completion_wake_workspace_index":                 "idx_stage_completion_wake_workspace_id",
	"514_governance_receipt_comment_idx":                        "idx_governance_receipt_comment_id",
	"516_provenance_export_log_workspace_idx":                   "idx_provenance_export_log_workspace_created",
	"519_governance_case_identity_uidx":                         "uq_governance_case_identity_generation",
	"520_governance_case_material_fingerprint_uidx":             "uq_governance_case_material_fingerprint",
	"521_governance_case_workspace_created_idx":                 "idx_governance_case_workspace_created",
	"522_governance_case_transition_identity_uidx":              "uq_governance_case_transition_revision",
	"523_governance_case_transition_cause_uidx":                 "uq_governance_case_transition_cause",
	"524_governance_case_transition_workspace_created_idx":      "idx_governance_case_transition_workspace_created",
	"525_governance_attempt_identity_uidx":                      "uq_governance_attempt_case_ordinal",
	"526_governance_attempt_active_agent_uidx":                  "uq_governance_attempt_active_agent",
	"527_governance_attempt_workspace_deadline_idx":             "idx_governance_attempt_workspace_deadline",
	"528_governance_evaluation_workspace_captured_idx":          "idx_governance_evaluation_workspace_captured",
	"529_governance_evaluation_source_identity_uidx":            "uq_governance_evaluation_source_identity",
	"530_governance_evaluation_source_workspace_object_idx":     "idx_governance_evaluation_source_workspace_object",
	"537_issue_duplicate_of_index":                              "idx_issue_duplicate_of",
	"532_governance_attempt_workspace_case_created_idx":         "idx_governance_attempt_workspace_case_created",
	"533_governance_attempt_workspace_created_idx":              "idx_governance_attempt_workspace_created",
	"534_governance_evaluation_workspace_case_captured_idx":     "idx_governance_evaluation_workspace_case_captured",
	"535_governance_case_transition_workspace_case_created_idx": "idx_governance_case_transition_workspace_case_created",
	"536_governance_receipt_workspace_comment_created_idx":      "idx_governance_receipt_workspace_comment_created",
	"552_governance_concurrency_guard_identity":                 "governance_concurrency_guard_identity_uidx",
	"553_governance_concurrency_hold_identity":                  "governance_concurrency_hold_identity_uidx",
	"930_decision_wait_open_issue_idx":                          "decision_wait_open_issue_idx",
	"9999977_issue_wakeup_done_prereq_idx":                      "idx_issue_wakeup_done_prereq_lookup",
	"99zzz97_issue_wakeup_default_workspace_capacity_idx":       "issue_wakeup_default_workspace_capacity_idx",
}

type requiredConcurrentIndex struct {
	IndexRegclass string
	TableRegclass string
	Unique        bool
	Columns       []string
	Predicate     string
}

var requiredConcurrentIndexes = map[string]requiredConcurrentIndex{
	"99zzz97_issue_wakeup_default_workspace_capacity_idx": {
		IndexRegclass: "issue_wakeup_default_workspace_capacity_idx",
		TableRegclass: "issue_wakeup",
		Columns:       []string{"workspace_id", "id"},
		Predicate:     "enabled AND system_rule IS NULL AND default_rule_key IS NOT NULL",
	},
	"999r_merge_queue_intake_removal_uidx": {
		IndexRegclass: "merge_queue_intake_removal_uidx",
		TableRegclass: "merge_queue_intake",
		Unique:        true,
		Columns:       []string{"removal_node_id"},
		Predicate:     "removal_node_id IS NOT NULL",
	},
	"999s_merge_queue_epoch_key_uidx": {
		IndexRegclass: "merge_queue_epoch_key_uidx",
		TableRegclass: "merge_queue_epoch",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "cause_key", "epoch_no"},
	},
	"999t_merge_queue_association_active_uidx": {
		IndexRegclass: "merge_queue_association_active_uidx",
		TableRegclass: "merge_queue_association",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "pr_number", "cause_key"},
		Predicate:     "ended_at IS NULL",
	},
	"999u_merge_queue_wait_unmet_uidx": {
		IndexRegclass: "merge_queue_wait_unmet_uidx",
		TableRegclass: "merge_queue_wait",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "pr_number", "issue_id"},
		Predicate:     "state = 'unmet'::text",
	},
	"999v_merge_queue_pr_close_uidx": {
		IndexRegclass: "merge_queue_pr_close_uidx",
		TableRegclass: "merge_queue_pr_close",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "pr_number", "closed_at"},
	},
	"999w_merge_queue_enqueue_event_node_uidx": {
		IndexRegclass: "merge_queue_enqueue_event_node_uidx",
		TableRegclass: "merge_queue_enqueue_event",
		Unique:        true,
		Columns:       []string{"node_id"},
	},
	"999x_merge_queue_state_pr_uidx": {
		IndexRegclass: "merge_queue_state_pr_uidx",
		TableRegclass: "merge_queue_state",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "pr_number"},
	},
	"962_agent_task_queue_one_active_per_chat": {
		IndexRegclass: "idx_agent_task_queue_one_active_per_chat",
		TableRegclass: "agent_task_queue",
		Unique:        true,
		Columns:       []string{"chat_session_id"},
		// Postgres stores IN (...) as = ANY (ARRAY[...]) in indpred.
		Predicate: "chat_session_id IS NOT NULL AND status = ANY (ARRAY['dispatched'::text, 'waiting_local_directory'::text, 'running'::text])",
	},
	"994_ci_watch_config_repo_uidx": {
		IndexRegclass: "ci_watch_config_repo_uidx",
		TableRegclass: "ci_watch_config",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name"},
	},
	"995_ci_failure_event_run_attempt_uidx": {
		IndexRegclass: "ci_failure_event_run_attempt_uidx",
		TableRegclass: "ci_failure_event",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "run_id", "run_attempt"},
	},
	"996_ci_watch_action_key_uidx": {
		IndexRegclass: "ci_watch_action_key_uidx",
		TableRegclass: "ci_watch_action",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "original_run_id", "action_kind"},
	},
	"997_ci_signature_owner_signature_uidx": {
		IndexRegclass: "ci_signature_owner_signature_uidx",
		TableRegclass: "ci_signature_owner",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "signature_hash"},
	},
	"998_ci_signature_owner_issue_uidx": {
		IndexRegclass: "ci_signature_owner_issue_uidx",
		TableRegclass: "ci_signature_owner",
		Unique:        true,
		Columns:       []string{"issue_id"},
	},
	"999_ci_failure_event_created_at_idx": {
		IndexRegclass: "ci_failure_event_created_at_idx",
		TableRegclass: "ci_failure_event",
		Columns:       []string{"created_at"},
	},
	"999c_ci_watch_event_notify_uidx": {
		IndexRegclass: "ci_watch_event_notify_uidx",
		TableRegclass: "ci_watch_event",
		Unique:        true,
		Columns:       []string{"workspace_id", "repo_owner", "repo_name", "signature_hash", "day"},
		Predicate:     "kind = 'notify'::text",
	},
	"9999939_agent_task_handoff_dispatch_idx": {
		IndexRegclass: "agent_task_queue_handoff_dispatch_uidx",
		TableRegclass: "agent_task_queue",
		Unique:        true,
		Columns:       []string{"handoff_dispatch_id"},
		Predicate:     "handoff_dispatch_id IS NOT NULL",
	},
	"9992_system1_observation_ci_event_subject_idx": {
		IndexRegclass: "system1_observation_ci_event_subject",
		TableRegclass: "system1_observation",
		Unique:        true,
		Columns:       []string{"workspace_id", "subject_id"},
		Predicate:     "kind = 'ci_event'::text",
	},
	"99953_system1_observation_route_event_id_idx": {
		IndexRegclass: "system1_observation_route_event_idx",
		TableRegclass: "system1_observation",
		Columns:       []string{"workspace_id", "event_id"},
		Predicate:     "kind = 'route'::text",
	},
	"99957_review_admission_deferral_key": {
		IndexRegclass: "review_admission_deferral_issue_agent_idx",
		TableRegclass: "review_admission_deferral",
		Unique:        true,
		Columns:       []string{"issue_id", "agent_id"},
	},
	"971_dm_progress_data_incident_follow_kind_idx": {
		IndexRegclass: "idx_dm_progress_data_incident_follow_kind",
		TableRegclass: "dm_progress_data_incident",
		Unique:        true,
		Columns:       []string{"follow_id", "kind"},
	},
	"621_chat_fork_operation_index": {
		IndexRegclass: "chat_session_fork_operation_idx",
		TableRegclass: "chat_session",
		Unique:        true,
		Columns:       []string{"forked_from_session_id", "fork_idempotency_key"},
		Predicate:     "forked_from_session_id IS NOT NULL",
	},
	"615_decision_request_comment_v2_index": {
		IndexRegclass: "comment_decision_request_kind_v2_uidx",
		TableRegclass: "comment",
		Unique:        true,
		Columns:       []string{"decision_request_id", "decision_comment_kind"},
		Predicate:     "decision_answer_id IS NULL AND decision_request_id IS NOT NULL",
	},
	"582_wakeup_definition_identity_index": {
		IndexRegclass: "issue_wakeup_definition_identity_idx",
		TableRegclass: "issue_wakeup_definition",
		Unique:        true,
		Columns:       []string{"workspace_id", "scope_kind", "scope_id", "rule_key"},
	},
	"584_wakeup_default_scope_index": {
		IndexRegclass: "issue_wakeup_default_scope_idx",
		TableRegclass: "issue_wakeup",
		Columns:       []string{"workspace_id", "default_scope_kind", "default_scope_id"},
		Predicate:     "enabled AND system_rule IS NULL AND default_rule_key IS NOT NULL",
	},
	"9999977_issue_wakeup_done_prereq_idx": {
		IndexRegclass: "idx_issue_wakeup_done_prereq_lookup",
		TableRegclass: "issue_wakeup",
		Columns:       []string{"workspace_id", "((condition ->> 'issue_id'::text))"},
		Predicate:     "enabled AND disabled_at IS NULL AND condition->>'type'::text = 'other_issue'::text AND condition->>'state'::text = 'done'::text",
	},
	"586_wakeup_aggregate_budget_identity_index": {
		IndexRegclass: "wakeup_aggregate_budget_identity_idx",
		TableRegclass: "wakeup_aggregate_budget",
		Unique:        true,
		Columns:       []string{"workspace_id", "scope_kind", "scope_id", "rule_key"},
	},
	"587_wakeup_aggregate_reservation_identity_index": {
		IndexRegclass: "wakeup_aggregate_reservation_identity_idx",
		TableRegclass: "wakeup_aggregate_reservation",
		Unique:        true,
		Columns:       []string{"workspace_id", "scope_kind", "scope_id", "rule_key", "task_id"},
	},
	"588_wakeup_aggregate_reservation_window_index": {
		IndexRegclass: "wakeup_aggregate_reservation_window_idx",
		TableRegclass: "wakeup_aggregate_reservation",
		Columns:       []string{"workspace_id", "scope_kind", "scope_id", "rule_key", "reserved_at"},
	},
	"589_wakeup_aggregate_blocked_index": {
		IndexRegclass: "issue_wakeup_aggregate_blocked_idx",
		TableRegclass: "issue_wakeup",
		Columns:       []string{"workspace_id", "aggregate_blocked_scope_kind", "aggregate_blocked_scope_id"},
		Predicate:     "aggregate_retry_at IS NOT NULL",
	},
	"591_wakeup_aggregate_reservation_age_index": {
		IndexRegclass: "wakeup_aggregate_reservation_age_idx",
		TableRegclass: "wakeup_aggregate_reservation",
		Columns:       []string{"reserved_at"},
	},
	"632_wakeup_scoped_event_id_index": {
		IndexRegclass: "wakeup_scoped_event_id_idx",
		TableRegclass: "wakeup_scoped_event",
		Unique:        true,
		Columns:       []string{"id"},
	},
	"633_wakeup_scoped_event_pending_index": {
		IndexRegclass: "wakeup_scoped_event_pending_idx",
		TableRegclass: "wakeup_scoped_event",
		Columns:       []string{"captured_at", "id"},
		Predicate:     "handled_at IS NULL",
	},
	"634_wakeup_scoped_event_handled_index": {
		IndexRegclass: "wakeup_scoped_event_handled_idx",
		TableRegclass: "wakeup_scoped_event",
		Columns:       []string{"handled_at"},
		Predicate:     "handled_at IS NOT NULL",
	},
	"635_wakeup_scoped_event_issue_index": {
		IndexRegclass: "wakeup_scoped_event_issue_idx",
		TableRegclass: "wakeup_scoped_event",
		Columns:       []string{"issue_id", "captured_at", "id"},
		Predicate:     "handled_at IS NULL",
	},
	"641_wakeup_definition_sweep_index": {
		IndexRegclass: "issue_wakeup_definition_sweep_idx",
		TableRegclass: "issue_wakeup_definition",
		Columns:       []string{"updated_at", "rule_key"},
		Predicate:     "NOT sweep_done OR sweep_revision <> revision",
	},
	"642_issue_project_keyset_index": {
		IndexRegclass: "idx_issue_project_id_keyset",
		TableRegclass: "issue",
		Columns:       []string{"project_id", "id"},
	},
	"643_wakeup_capacity_held_index": {
		IndexRegclass: "issue_wakeup_capacity_held_idx",
		TableRegclass: "issue_wakeup",
		Columns:       []string{"updated_at", "id"},
		Predicate:     "capacity_reason IS NOT NULL",
	},
	"644_wakeup_scoped_event_delayed_index": {
		IndexRegclass: "wakeup_scoped_event_delayed_idx",
		TableRegclass: "wakeup_scoped_event",
		Columns:       []string{"captured_at", "id"},
		Predicate:     "handled_at IS NULL AND retry_at IS NOT NULL",
	},
	"555_governance_budget_reservation_receipt_idx": {
		IndexRegclass: "governance_budget_reservation_receipt_uidx",
		TableRegclass: "governance_budget_reservation",
		Unique:        true,
		Columns:       []string{"workspace_id", "settlement_receipt_id"},
		Predicate:     "settlement_receipt_id IS NOT NULL",
	},
	"556_governance_budget_reservation_root_window_idx": {
		IndexRegclass: "governance_budget_reservation_root_window_idx",
		TableRegclass: "governance_budget_reservation",
		Columns:       []string{"workspace_id", "budget_root_id", "window_start", "reservation_id"},
	},
	"557_governance_budget_outbox_due_idx": {
		IndexRegclass: "governance_budget_outbox_due_idx",
		TableRegclass: "governance_budget_outbox",
		Columns:       []string{"workspace_id", "state", "created_at", "event_id"},
	},
	"558_governance_budget_reservation_attempt_obligation_uidx": {
		IndexRegclass: "governance_budget_reservation_attempt_obligation_uidx",
		TableRegclass: "governance_budget_reservation",
		Unique:        true,
		Columns:       []string{"workspace_id", "attempt_id", "obligation_id"},
	},
	"572_governance_budget_window_overlap_idx": {
		IndexRegclass: "governance_budget_window_overlap_idx",
		TableRegclass: "governance_budget_window",
		Columns:       []string{"workspace_id", "window_end", "window_start"},
	},
	"573_governance_budget_reservation_open_window_idx": {
		IndexRegclass: "governance_budget_reservation_open_window_idx",
		TableRegclass: "governance_budget_reservation",
		Columns:       []string{"workspace_id", "window_start"},
		Predicate:     "state = 'reserved'::text",
	},
}

// concurrentDownIndexCleanups covers every migration whose down direction
// rebuilds an index with CREATE INDEX CONCURRENTLY. An interrupted rollback
// can leave an INVALID relation behind. IF NOT EXISTS would then silently skip
// the retry, while a bare CREATE would stay wedged on "already exists"; both
// cases need direction-specific cleanup before the rollback can retry safely.
var concurrentDownIndexCleanups = map[string]string{
	"751_github_dispatch_drop_body_key":                     "idx_github_webhook_dispatch_key",
	"729_github_revision_body_key":                          "idx_github_webhook_revision_key",
	"616_decision_request_comment_index_retire":             "comment_decision_request_kind_uidx",
	"99zzz80_task_usage_hourly_drop_legacy_key":             "uq_task_usage_hourly_key",
	"99zzz81_task_usage_hourly_dirty_drop_legacy_key":       "uq_task_usage_hourly_dirty_key",
	"99zzz70_drop_remote_app_connection_owner_idx":          "uq_remote_app_connection_owner",
	"99zzzz50_project_folder_drop_workspace_name_idx":       "uq_project_folder_workspace_name",
	"99zzzza6_agent_name_unique_rollback_idx":               "agent_workspace_name_unique",
	"144_drop_agent_task_queue_chat_pending_v1":             "idx_agent_task_queue_chat_pending",
	"171_drop_legacy_label_namespace_index":                 "issue_label_workspace_name_lower_idx",
	"256_drop_agent_task_queue_chat_pending_v2":             "idx_agent_task_queue_chat_pending_v2",
	"258_drop_pending_issue_agent_v1":                       "idx_one_pending_task_per_issue_agent",
	"262_drop_agent_task_queue_terminal_completed_at_v1":    "idx_agent_task_queue_terminal_completed_at",
	"422_channel_chat_route_history":                        "channel_chat_session_binding_installation_id_channel_chat_i_key",
	"300_drop_redundant_issue_workspace_number_index":       "idx_issue_workspace_number",
	"301_drop_redundant_sys_cron_job_plan_index":            "idx_sys_cron_exec_job_plan",
	"302_drop_redundant_channel_chat_session_binding_index": "idx_channel_chat_session_binding_session",
	"303_drop_redundant_lark_chat_session_binding_index":    "idx_lark_chat_session_binding_session",
	"312_drop_global_plugin_identity_key_index":             "idx_plugin_identity_key",
	"371_comment_content_search_index_strategy":             "idx_comment_content_trgm",
	"375_drop_issue_last_activity_index":                    "idx_issue_workspace_last_activity",
	"391_drop_agent_task_queue_dispatched_prepare_index":    "idx_agent_task_queue_dispatched_prepare",
	"437_drop_agent_runtime_last_seen_at_index":             "idx_agent_runtime_last_seen_at",
	"450_drop_comment_delegated_failure_pending_index":      "idx_comment_delegated_failure_pending",
	"453_drop_pending_issue_agent_unique":                   "idx_one_pending_task_per_issue_agent_v2",
	"548_task_supplement_comment_task_index":                "task_supplement_comment_uidx",
	"454_drop_comment_content_bigm_index":                   "idx_comment_content_bigm",
	"455_drop_comment_content_trgm_index":                   "idx_comment_content_trgm",
	"463_drop_issue_description_bigm_index":                 "idx_issue_description_bigm",
	"464_drop_issue_description_trgm_index":                 "idx_issue_description_trgm",
	"473_drop_agent_task_queue_chat_with_session_index":     "idx_agent_task_queue_chat_with_session_created_at",
	"574_drop_github_merge_announcement_identity_index":     "uq_github_merge_announcement_identity",
	"575_drop_github_merge_announcement_pending_index":      "idx_github_merge_announcement_pending_claim",
	"612_decision_target_primary_key":                       "decision_intent_target_uidx",
	"99zzz49_drop_attachment_workspace_index":               "idx_attachment_workspace",
}

var preMigrationHooks = func() map[string]preMigrationHook {
	hooks := map[string]preMigrationHook{
		"103_drop_legacy_daily_rollups":                         runTaskUsageHourlyHook,
		"198_agent_task_attribution_strict_constraint_validate": runAttributionStrictHook,
		"431_chat_explicit_origin_backfill":                     runChatOriginBackfillHook,
	}
	for version, index := range concurrentIndexCleanups {
		hooks[version] = cleanupInvalidConcurrentIndexHook(index)
	}
	// CHE-2910: report DMs that already hold more than one active task. A
	// duplicate would make the unique build fail and leave an INVALID index with
	// no row detail. The hook only reads; resolving the rows is an operator call.
	const oneActiveChatVersion = "962_agent_task_queue_one_active_per_chat"
	cleanup := hooks[oneActiveChatVersion]
	hooks[oneActiveChatVersion] = func(ctx context.Context, pool *pgxpool.Pool) error {
		if err := cleanup(ctx, pool); err != nil {
			return err
		}
		return refuseDuplicateActiveChatTasks(ctx, pool)
	}
	// CHE-7535 S1: copy fork data into an upstream-owned table, after the
	// version's own invalid-index cleanup.
	for version, copyHook := range forkDataCopyHooks {
		cleanup := hooks[version]
		hooks[version] = func(ctx context.Context, pool *pgxpool.Pool) error {
			if cleanup != nil {
				if err := cleanup(ctx, pool); err != nil {
					return err
				}
			}
			return copyHook(ctx, pool)
		}
	}
	return hooks
}()

var preRollbackHooks = func() map[string]preMigrationHook {
	hooks := make(map[string]preMigrationHook, len(concurrentDownIndexCleanups)+len(sourceContextMigrationVersions)+1)
	for version, index := range concurrentDownIndexCleanups {
		hooks[version] = cleanupInvalidConcurrentIndexHook(index)
	}
	// Source-context indexes are split into one-statement concurrent
	// migrations. Register the guard on every step so a rollback from any
	// partially applied version fails before dropping its first live index.
	for _, version := range sourceContextMigrationVersions {
		hooks[version] = ensureSourceContextRollbackSafe
	}
	hooks["430_channel_outbound_message_binding_index"] = refuseChannelChatRouteHistoryRollback
	hooks["612_decision_target_primary_key"] = func(ctx context.Context, pool *pgxpool.Pool) error {
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'; ALTER TABLE IF EXISTS decision_intent_target DROP CONSTRAINT IF EXISTS decision_intent_target_pkey")
			return err
		}); err != nil {
			return err
		}
		return cleanupInvalidConcurrentIndexHook("decision_intent_target_uidx")(ctx, pool)
	}
	return hooks
}()

var sourceContextMigrationVersions = []string{
	"407_issue_source_context",
	"408_issue_source_context_id_index",
	"409_issue_source_context_issue_index",
	"410_issue_source_context_origin_task_index",
	"411_attachment_source_context_index",
	"412_issue_source_context_object_intent_key_index",
	"413_issue_source_context_object_intent_due_index",
	"414_issue_source_context_object_intent_context_index",
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func refuseChannelChatRouteHistoryRollback(ctx context.Context, pool *pgxpool.Pool) error {
	return refuseChannelChatRouteHistoryRollbackWith(ctx, pool)
}

func runChatOriginBackfillHook(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := chatoriginbackfill.Hook(ctx, pool, chatoriginbackfill.HookOptions{})
	return err
}

func refuseChannelChatRouteHistoryRollbackWith(ctx context.Context, query rowQuerier) error {
	var channelChatRouteStateExists bool
	if err := query.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM channel_chat_session_binding AS binding
			LEFT JOIN chat_session AS session ON session.id = binding.chat_session_id
			WHERE binding.retired_at IS NOT NULL
			   OR session.explicitly_created_at IS NOT NULL
		)
	`).Scan(&channelChatRouteStateExists); err != nil {
		return fmt.Errorf("check channel chat route state: %w", err)
	}
	if channelChatRouteStateExists {
		return errors.New("cannot roll back channel chat routes after /new has created a channel Chat")
	}
	return nil
}

var upMigrationConditions = map[string]migrationCondition{
	// Preserve applied history; pending 469 is superseded by the bounded expand
	// migration. SaaS backfills separately; self-host converges in 491.
	"469_issue_status_lifecycle_categories": skipMigration("superseded by 478 expansion and 491 convergence (MUL-7365)"),
	// Current search no longer consumes an issue-description GIN. Fresh installs
	// should not build the historical fallback only to retire it at migration 464.
	"139_issue_description_trgm_index": skipMigration("issue description search indexes are retired by migration 464"),
	// Current search no longer consumes a comment-content GIN. Fresh installs
	// should not build the historical fallback only to retire it at migration 455.
	"140_comment_content_trgm_index": skipMigration("comment content search indexes are retired by migration 455"),
	// Existing pg_bigm deployments already have both indexes. Remove the
	// fallback only after proving the preferred index has the exact usable shape;
	// pg_bigm-less self-hosted databases keep trgm and record 371 as a no-op.
	"371_comment_content_search_index_strategy": whenIndexUsable(commentContentBigramIndex),
	// The properties prefilter index is an optimization, not a correctness
	// requirement: build it where pg_bigm exists and record a no-op everywhere
	// else, rather than failing the run (and with it backend startup) on every
	// database without the extension.
	"446_issue_properties_bigm_index": whenOperatorClassAvailable(pgBigmOperatorClass),
}

// Migrations 454 and 455 restore the mutually exclusive comment search index
// selected before its retirement: pg_bigm deployments get the preferred bigram
// index, while pg_bigm-less self-hosted deployments get the trigram fallback.
// Migration 463 independently restores the optional issue-description bigram;
// migration 464's portable trigram rollback is unconditional.
var downMigrationConditions = map[string]migrationCondition{
	"454_drop_comment_content_bigm_index":   whenOperatorClassAvailable(pgBigmOperatorClass),
	"455_drop_comment_content_trgm_index":   whenOperatorClassUnavailable(pgBigmOperatorClass),
	"463_drop_issue_description_bigm_index": whenOperatorClassAvailable(pgBigmOperatorClass),
}

func hooksForDirection(direction string) map[string]preMigrationHook {
	switch direction {
	case "up":
		return preMigrationHooks
	case "down":
		return preRollbackHooks
	default:
		return nil
	}
}

func ensureSourceContextRollbackSafe(ctx context.Context, pool *pgxpool.Pool) error {
	var dataExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM issue_source_context)
		    OR EXISTS (SELECT 1 FROM attachment WHERE source_context_id IS NOT NULL)
		    OR EXISTS (SELECT 1 FROM issue_source_context_object_intent)
	`).Scan(&dataExists); err != nil {
		return fmt.Errorf("inspect source-context rollback ownership: %w", err)
	}
	if dataExists {
		return errors.New("cannot roll back issue source context while captured data or stored objects still exist; remove source-context captures and their stored objects through application cleanup, then retry")
	}
	return nil
}

func conditionsForDirection(direction string) map[string]migrationCondition {
	switch direction {
	case "up":
		return upMigrationConditions
	case "down":
		return downMigrationConditions
	default:
		return nil
	}
}

func skipMigration(reason string) migrationCondition {
	return func(context.Context, *pgxpool.Conn) (bool, string, error) {
		return false, reason, nil
	}
}

func whenIndexUsable(requirement usableIndexRequirement) migrationCondition {
	return func(ctx context.Context, conn *pgxpool.Conn) (bool, string, error) {
		usable, err := indexIsUsable(ctx, conn, requirement)
		if err != nil {
			return false, "", err
		}
		if !usable {
			return false, fmt.Sprintf("preferred index %s is unavailable or unusable", requirement.IndexRegclass), nil
		}
		return true, "", nil
	}
}

func whenIndexNotUsable(requirement usableIndexRequirement) migrationCondition {
	return func(ctx context.Context, conn *pgxpool.Conn) (bool, string, error) {
		usable, err := indexIsUsable(ctx, conn, requirement)
		if err != nil {
			return false, "", err
		}
		if usable {
			return false, fmt.Sprintf("preferred index %s is ready", requirement.IndexRegclass), nil
		}
		return true, "", nil
	}
}

// whenOperatorClassAvailable lets a migration's SQL run only where the operator
// class it names is installed, owned by the expected extension, and visible on
// the search_path the migration itself will resolve the unqualified name
// against — the condition runs on the same pinned connection as the SQL.
//
// Checking the extension alone would be weaker: an opclass in a schema outside
// the search_path still fails the CREATE INDEX, which would abort the run.
func whenOperatorClassAvailable(opclass extensionOperatorClass) migrationCondition {
	return func(ctx context.Context, conn *pgxpool.Conn) (bool, string, error) {
		var available bool
		if err := conn.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_opclass opc
				JOIN pg_am am ON am.oid = opc.opcmethod
				JOIN pg_depend dep
				  ON dep.classid = 'pg_opclass'::regclass
				 AND dep.objid = opc.oid
				 AND dep.refclassid = 'pg_extension'::regclass
				 AND dep.deptype = 'e'
				JOIN pg_extension ext ON ext.oid = dep.refobjid
				WHERE opc.opcname = $1
				  AND am.amname = $2
				  AND ext.extname = $3
				  AND pg_opclass_is_visible(opc.oid)
			)
		`, opclass.OperatorClass, opclass.AccessMethod, opclass.Extension).Scan(&available); err != nil {
			return false, "", fmt.Errorf("inspect operator class %q: %w", opclass.OperatorClass, err)
		}
		if !available {
			return false, fmt.Sprintf("operator class %s (%s) is not installed", opclass.OperatorClass, opclass.Extension), nil
		}
		return true, "", nil
	}
}

func whenOperatorClassUnavailable(opclass extensionOperatorClass) migrationCondition {
	availableCondition := whenOperatorClassAvailable(opclass)
	return func(ctx context.Context, conn *pgxpool.Conn) (bool, string, error) {
		available, _, err := availableCondition(ctx, conn)
		if err != nil {
			return false, "", err
		}
		if available {
			return false, fmt.Sprintf("operator class %s (%s) is installed", opclass.OperatorClass, opclass.Extension), nil
		}
		return true, "", nil
	}
}

// indexIsUsable fails closed: every property needed by the search query must
// match before a fallback index may be skipped or removed. In particular, the
// preferred relation must be a live, ready, valid, non-partial GIN expression
// index owned by the expected extension. A same-named stale or drifted index is
// treated as unusable, preserving the fallback.
func indexIsUsable(ctx context.Context, conn *pgxpool.Conn, requirement usableIndexRequirement) (bool, error) {
	var usable bool
	err := conn.QueryRow(ctx, `
		SELECT COALESCE(
			idx.relkind = 'i'
			AND i.indisvalid
			AND i.indisready
			AND i.indislive
			AND NOT i.indisunique
			AND i.indpred IS NULL
			AND i.indexprs IS NOT NULL
			AND i.indrelid = to_regclass($2)
			AND i.indnkeyatts = 1
			AND i.indnatts = 1
			AND am.amname = $3
			AND opc.opcname = $4
			AND pg_get_indexdef(i.indexrelid, 1, FALSE) = $5
			AND EXISTS (
				SELECT 1
				FROM pg_depend dep
				JOIN pg_extension ext ON ext.oid = dep.refobjid
				WHERE dep.classid = 'pg_opclass'::regclass
				  AND dep.objid = opc.oid
				  AND dep.refclassid = 'pg_extension'::regclass
				  AND dep.deptype = 'e'
				  AND ext.extname = $6
			),
			FALSE
		)
		FROM pg_class idx
		LEFT JOIN pg_index i ON i.indexrelid = idx.oid
		LEFT JOIN pg_am am ON am.oid = idx.relam
		-- pg_index.indclass is an int2vector, whose subscripts start at zero.
		LEFT JOIN pg_opclass opc ON opc.oid = i.indclass[0]
		WHERE idx.oid = to_regclass($1)
	`,
		requirement.IndexRegclass,
		requirement.TableRegclass,
		requirement.AccessMethod,
		requirement.OperatorClass,
		requirement.Expression,
		requirement.Extension,
	).Scan(&usable)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect preferred index %q: %w", requirement.IndexRegclass, err)
	}
	return usable, nil
}

// cleanupInvalidConcurrentIndexHook removes an INVALID index left by an
// interrupted or failed CREATE INDEX CONCURRENTLY before the migration retries.
// Without this guard, CREATE INDEX ... IF NOT EXISTS would treat the leftover
// relation as success and allow a later migration to drop the still-valid old
// index. Non-index relations fail closed instead of being dropped implicitly.
func cleanupInvalidConcurrentIndexHook(indexRegclass string) preMigrationHook {
	return func(ctx context.Context, pool *pgxpool.Pool) error {
		var schemaName, relationName string
		var isIndex, isValid bool
		err := pool.QueryRow(ctx, `
			SELECT n.nspname, c.relname, c.relkind = 'i', COALESCE(i.indisvalid, FALSE)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			LEFT JOIN pg_index i ON i.indexrelid = c.oid
			WHERE c.oid = to_regclass($1)
		`, indexRegclass).Scan(&schemaName, &relationName, &isIndex, &isValid)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect concurrent index %q: %w", indexRegclass, err)
		}
		if !isIndex {
			return fmt.Errorf("relation %q exists but is not an index", indexRegclass)
		}
		if isValid {
			return nil
		}

		qualifiedName := pgx.Identifier{schemaName, relationName}.Sanitize()
		if _, err := pool.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+qualifiedName); err != nil {
			return fmt.Errorf("drop invalid concurrent index %s: %w", qualifiedName, err)
		}
		slog.Warn("removed invalid index before migration retry", "index", qualifiedName)
		return nil
	}
}

func verifyRequiredConcurrentIndex(ctx context.Context, conn *pgxpool.Conn, version string) error {
	requirement, ok := requiredConcurrentIndexes[version]
	if !ok {
		return nil
	}

	var isIndex, isValid, isReady, tableMatches, isUnique bool
	var accessMethod, predicate string
	var columns []string
	err := conn.QueryRow(ctx, `
		SELECT c.relkind = 'i',
		       COALESCE(i.indisvalid, FALSE),
		       COALESCE(i.indisready, FALSE),
		       COALESCE(i.indrelid = to_regclass($2), FALSE),
		       COALESCE(i.indisunique, FALSE),
		       COALESCE(am.amname, ''),
		       COALESCE((
		           SELECT array_agg(pg_get_indexdef(i.indexrelid, key_position, FALSE) ORDER BY key_position)
		           FROM generate_series(1, i.indnkeyatts) AS key_position
		       ), ARRAY[]::text[]),
		       COALESCE(pg_get_expr(i.indpred, i.indrelid), '')
		FROM pg_class AS c
		LEFT JOIN pg_index AS i ON i.indexrelid = c.oid
		LEFT JOIN pg_am AS am ON am.oid = c.relam
		WHERE c.oid = to_regclass($1)
	`, requirement.IndexRegclass, requirement.TableRegclass).Scan(
		&isIndex,
		&isValid,
		&isReady,
		&tableMatches,
		&isUnique,
		&accessMethod,
		&columns,
		&predicate,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("required index %q is missing", requirement.IndexRegclass)
	}
	if err != nil {
		return fmt.Errorf("inspect required index %q: %w", requirement.IndexRegclass, err)
	}
	if !isIndex {
		return fmt.Errorf("required relation %q is not an index", requirement.IndexRegclass)
	}
	if !isValid || !isReady {
		return fmt.Errorf("required index %q is not valid and ready", requirement.IndexRegclass)
	}
	if !tableMatches || accessMethod != "btree" || isUnique != requirement.Unique || !equalIndexColumns(columns, requirement.Columns) || normalizeIndexPredicate(predicate) != normalizeIndexPredicate(requirement.Predicate) {
		return fmt.Errorf("required index %q has an unexpected definition", requirement.IndexRegclass)
	}
	return nil
}

func equalIndexColumns(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func normalizeIndexPredicate(predicate string) string {
	return strings.ToLower(strings.NewReplacer(" ", "", "\n", "", "\t", "", "(", "", ")", "").Replace(predicate))
}

func runTaskUsageHourlyHook(ctx context.Context, pool *pgxpool.Pool) error {
	res, err := taskusagebackfill.Hook(ctx, pool, taskusagebackfill.HookOptions{})
	if err != nil {
		return fmt.Errorf("task_usage_hourly pre-103 hook: %w", err)
	}
	if res.Skipped != "" {
		slog.Info("task_usage hourly rollup hook: skipped",
			"reason", res.Skipped,
			"watermark_stamped", res.WatermarkStamped)
		return nil
	}
	slog.Info("task_usage hourly rollup hook: backfill complete",
		"slices", res.SlicesProcessed,
		"rows_touched", res.RowsTouched,
		"from", res.From.Format("2006-01-02T15:04:05Z07:00"),
		"to", res.To.Format("2006-01-02T15:04:05Z07:00"))
	return nil
}

// runAttributionStrictHook backfills accountable_user_id from
// originator_user_id before migration 198 validates the strict attribution
// constraint, so self-hosted upgrades that never ran the out-of-band
// backfill recover automatically (GH #5544 / MUL-4897).
func runAttributionStrictHook(ctx context.Context, pool *pgxpool.Pool) error {
	res, err := attributionbackfill.Hook(ctx, pool, attributionbackfill.HookOptions{})
	if err != nil {
		return fmt.Errorf("attribution strict-constraint pre-198 hook: %w", err)
	}
	slog.Info("attribution backfill hook: complete",
		"rows_backfilled", res.RowsBackfilled,
		"batches", res.Batches,
		"mismatch_normalized", res.MismatchNormalized)
	return nil
}

// migrationAdvisoryLockKey is the int64 identifier used with Postgres
// pg_advisory_lock to serialize the migration loop across concurrent
// runners (multi-replica backend Deployment, scale-up, or a manual
// `migrate up` overlapping with pod startup). The exact value is
// arbitrary — it just needs to be stable across every process that runs
// migrations against the same database. See GitHub multica-ai/multica#3647.
const migrationAdvisoryLockKey int64 = 7244554146635925501

// defaultSchemaMigrationsTable is the unqualified name of the bookkeeping
// table that tracks which migrations have been applied. Tests override
// this so a concurrent-race harness can run against the same shared
// Postgres without colliding with the production table.
const defaultSchemaMigrationsTable = "schema_migrations"

// runOptions carries everything runMigrations needs that is not the
// pool itself. Tests use it to inject a hermetic migrations directory,
// a unique per-test bookkeeping table, and a unique advisory-lock key
// that doesn't collide with any other migration runner sharing the same
// Postgres instance.
type runOptions struct {
	// Direction is "up" or "down".
	Direction string
	// Files is the ordered list of .sql files to apply. Production callers
	// pass migrations.Files(direction); tests pass a curated set written
	// to a t.TempDir().
	Files []string
	// SchemaMigrationsTable is the bookkeeping table to read/write.
	// May be schema-qualified (e.g. "migrate_test_xyz.schema_migrations").
	// Empty means defaultSchemaMigrationsTable.
	SchemaMigrationsTable string
	// AdvisoryLockKey is the int64 used with pg_advisory_lock. Zero means
	// migrationAdvisoryLockKey. Tests pass a unique key per run so
	// concurrent test workers do not block on the production migration
	// runner if it happens to share the database.
	AdvisoryLockKey int64
	// Hooks maps migration version → pre-migration hook. The hook
	// receives the pool (not the loop's pinned conn) so it can take
	// its own session-level locks. nil or missing entries mean "no
	// hook" and the migration runs straight through. Production main()
	// passes the direction-specific hook map; tests leave this nil unless they
	// exercise a hook.
	Hooks map[string]preMigrationHook
	// Conditions maps migration version → a read-only gate that decides
	// whether the SQL file should execute. A false result still advances the
	// migration ledger, allowing later migrations to run in environments where
	// this version's DDL is intentionally unnecessary.
	Conditions map[string]migrationCondition
	// ContractAttempt is the attempt id a contract migration records in its
	// schema_contracts row and exposes to its SQL as the transaction-local
	// setting multica.contract_attempt. Empty means NULL / ''. main() reads
	// it from MULTICA_CONTRACT_ATTEMPT.
	ContractAttempt string
}

// contractAttemptEnv names the environment variable that carries the attempt
// id of a contract migration (N5a writes it, the runner records it).
const contractAttemptEnv = "MULTICA_CONTRACT_ATTEMPT"

// usage is printed on any argument error. Kept as a single literal so the
// "up|down" line and the "--to" line always describe the same two commands.
const usage = "Usage: go run ./cmd/migrate <up|down> [--to <version>]"

// parseToFlag reads an optional "--to <version>" flag from the arguments
// that follow the up/down positional argument. It returns "" when the flag
// is absent, which callers treat as "no bound" — i.e. the existing
// unbounded behavior for both up and down. version is the migration's
// filename stem exactly as migrations.ExtractVersion returns it (e.g.
// "460_agent_task_queue_autopilot_run_created_at_index"), not a bare
// integer: numeric prefixes are not globally unique (e.g. two files both
// start "020_"), so only the full stem identifies one migration.
func parseToFlag(direction string, args []string) (string, error) {
	fs := flag.NewFlagSet("migrate "+direction, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	toVersion := fs.String("to", "", "roll back down to (and including) this version, stopping before any earlier migration")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected argument(s): %v", fs.Args())
	}
	if *toVersion == "" {
		return "", nil
	}
	if direction != "down" {
		return "", fmt.Errorf("--to is only valid with \"down\"")
	}
	return *toVersion, nil
}

// boundDownFiles trims an already-direction-sorted "down" file list (as
// produced by migrations.Files("down"), i.e. reverse-lexicographic — the
// same order runMigrations walks) so it stops as soon as it reaches
// toVersion, without rolling that migration itself back. The bound is
// inclusive of every migration strictly newer than toVersion and excludes
// toVersion and everything older: rolling "back to" a version means the
// database ends up AT that version, still applied.
//
// This never removes files from the middle or reorders them — it only cuts
// the tail once the target version is found — so every hook/condition
// lookup keyed by version in hooksForDirection/conditionsForDirection still
// sees the exact same version strings it always would for the migrations
// that do run.
//
// An unknown toVersion (no down migration file matches it) is a hard error:
// silently running the full unbounded rollback when the caller asked for a
// specific stop point would be exactly the overshoot this flag exists to
// prevent.
func boundDownFiles(downFiles []string, toVersion string) ([]string, error) {
	for i, file := range downFiles {
		if migrations.ExtractVersion(file) == toVersion {
			return downFiles[:i], nil
		}
	}
	return nil, fmt.Errorf("version %q not found among known down migrations (check the exact filename stem, e.g. %q)", toVersion, migrations.ExtractVersion(firstOrEmpty(downFiles)))
}

// firstOrEmpty returns files[0] or "" for an empty slice, so the error
// message in boundDownFiles has a concrete example to show without a
// separate nil-check at every call site.
func firstOrEmpty(files []string) string {
	if len(files) == 0 {
		return ""
	}
	return files[0]
}

func main() {
	logger.Init()

	if len(os.Args) < 2 {
		fmt.Println(usage)
		os.Exit(1)
	}

	direction := os.Args[1]
	if direction != "up" && direction != "down" {
		fmt.Println(usage)
		os.Exit(1)
	}

	// --to is a bounded-rollback mode: only valid for "down". Bare "up" and
	// bare "down" (no flag) keep their existing, unbounded behavior exactly
	// as before — "down" with no --to still walks every applied migration
	// back to 001, same as it always has. This is additive: it does not
	// repurpose os.Args[1] or change what happens when --to is absent.
	toVersion, err := parseToFlag(direction, os.Args[2:])
	if err != nil {
		fmt.Println(usage)
		fmt.Println(err)
		os.Exit(1)
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://multica:multica@localhost:5432/multica?sslmode=disable"
	}

	startupSettings := dbstartup.SettingsFromEnv()
	pool, err := newMigratorPool(context.Background(), dbURL, startupSettings.ConnectTimeout)
	if err != nil {
		slog.Error("unable to connect to database", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	files, err := migrations.Files(direction)
	if err != nil {
		slog.Error("failed to find migration files", "error", err)
		os.Exit(1)
	}

	if toVersion != "" {
		files, err = boundDownFiles(files, toVersion)
		if err != nil {
			slog.Error("invalid --to target", "error", err)
			os.Exit(1)
		}
	}

	options := runOptions{
		Direction:  direction,
		Files:      files,
		Hooks:      hooksForDirection(direction),
		Conditions: conditionsForDirection(direction),

		ContractAttempt: os.Getenv(contractAttemptEnv),
	}
	startupCtx, stopStartup := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopStartup()
	retryOptions := startupSettings.RetryOptions()
	retryOptions.ShouldRetry = dbstartup.IsTransientDatabaseError
	retryOptions.OnRetry = func(event dbstartup.RetryEvent) {
		slog.Warn("database unavailable before migrations; retrying",
			"attempt", event.Attempt,
			"retry_in", event.Delay,
			"error", event.Err,
		)
	}
	if err := dbstartup.Retry(startupCtx, retryOptions, pool.Ping); err != nil {
		slog.Error("unable to ping database", "error", err)
		os.Exit(1)
	}

	migrationErr := runMigrations(startupCtx, pool, options)
	if migrationErr != nil && startupSettings.StartupTimeout > 0 && dbstartup.IsTransientDatabaseError(migrationErr) {
		slog.Warn("migration interrupted by database unavailability; retrying", "error", migrationErr)
		migrationRetryOptions := startupSettings.RetryOptions()
		migrationRetryOptions.ShouldRetry = dbstartup.IsTransientDatabaseError
		migrationRetryOptions.AllowOperationPastTimeout = true
		migrationRetryOptions.OnRetry = func(event dbstartup.RetryEvent) {
			slog.Warn("database unavailable during migration retry",
				"attempt", event.Attempt,
				"retry_in", event.Delay,
				"error", event.Err,
			)
		}
		migrationErr = dbstartup.Retry(startupCtx, migrationRetryOptions, func(attemptCtx context.Context) error {
			if err := pool.Ping(attemptCtx); err != nil {
				return fmt.Errorf("ping database: %w", err)
			}
			return runMigrations(attemptCtx, pool, options)
		})
	}
	if migrationErr != nil {
		slog.Error("migration run failed", "error", migrationErr)
		os.Exit(1)
	}

	fmt.Println("Done.")
}

// migrationReportPrefix marks a notice a migration raises on purpose to say
// what it changed, e.g.
//
//	RAISE NOTICE 'migration report: renamed % row(s)', n;
//
// Only these reach the migration log. The server's own notices cannot be told
// apart from a deliberate RAISE by condition code — "does not exist, skipping"
// and the rename notice of ADD CONSTRAINT ... USING INDEX both carry SQLSTATE
// 00000 — so the marker is explicit.
const migrationReportPrefix = "migration report: "

// migrationReport returns the text of a notice raised with
// migrationReportPrefix, and false for every other notice.
func migrationReport(notice *pgconn.Notice) (string, bool) {
	return strings.CutPrefix(notice.Message, migrationReportPrefix)
}

// logMigrationNotice forwards migration reports to the migration log. pgx
// drops server notices unless a handler is set, so without it the per-row
// report a data-repair migration prints (e.g. 476) never reached whoever ran
// the deploy.
func logMigrationNotice(_ *pgconn.PgConn, notice *pgconn.Notice) {
	if report, ok := migrationReport(notice); ok {
		slog.Info("migration report", "message", report)
	}
}

// migrateEnforcedStatementTimeoutEnv, migrateEnforcedLockTimeoutEnv, and
// migrateAttemptLockKeyEnv are D2 CD-supervision-only inputs (CHE-372). They
// are unset by default, so newMigratorPool behaves exactly like
// dbstartup.NewPool for every existing caller. When both timeout vars are
// set to positive millisecond values, every physical connection this
// migrator's pool opens — the pinned advisory-lock connection and every
// hook connection its pool opens afterward alike — has statement_timeout/
// lock_timeout enforced and read back after connecting, regardless of any
// conflicting "options=" the DATABASE_URL itself carries. See
// dbstartup.NewPoolWithEnforcedTimeouts for why this must run inside the
// pool's own connection lifecycle rather than as an external probe.
//
// migrateAttemptLockKeyEnv, when set to a nonzero int64, is a fresh,
// cryptographically random secret the CD supervisor generates once per
// attempt and passes ONLY through this environment variable — never logged,
// never written to any file, never part of a connection string. It is
// acquired in shared advisory-lock mode on every connection this pool
// opens, marking each one as attempt-bound so the supervisor's fencing
// checks can distinguish "a session this attempt actually opened" from "a
// foreign session merely authenticated as the same database role."
//
// Every path below routes through dbstartup.ParsePoolConfig internally
// (NewPool directly, NewPoolWithEnforcedTimeouts via its own call to it),
// which is exactly where logMigrationNotice (added by the upstream v0.4.44
// sync, CHE-548) attaches OnNotice — so migration-report log forwarding
// applies identically whether or not D2's enforced timeouts/attempt-lock
// are active.
const (
	migrateEnforcedStatementTimeoutEnv = "MULTICA_INTERNAL_D2_ENFORCED_STATEMENT_TIMEOUT_MS"
	migrateEnforcedLockTimeoutEnv      = "MULTICA_INTERNAL_D2_ENFORCED_LOCK_TIMEOUT_MS"
	migrateAttemptLockKeyEnv           = "MULTICA_INTERNAL_D2_ATTEMPT_LOCK_KEY"
)

func newMigratorPool(ctx context.Context, dbURL string, connectTimeout time.Duration) (*pgxpool.Pool, error) {
	statementTimeoutRaw := os.Getenv(migrateEnforcedStatementTimeoutEnv)
	lockTimeoutRaw := os.Getenv(migrateEnforcedLockTimeoutEnv)
	attemptLockKeyRaw := os.Getenv(migrateAttemptLockKeyEnv)
	if statementTimeoutRaw == "" && lockTimeoutRaw == "" && attemptLockKeyRaw == "" {
		poolConfig, err := dbstartup.ParsePoolConfig(dbURL, connectTimeout)
		if err != nil {
			return nil, err
		}
		poolConfig.ConnConfig.OnNotice = logMigrationNotice
		return pgxpool.NewWithConfig(ctx, poolConfig)
	}
	statementTimeoutMs, err := strconv.ParseInt(statementTimeoutRaw, 10, 64)
	if err != nil || statementTimeoutMs <= 0 {
		return nil, fmt.Errorf("%s must be a positive integer of milliseconds, got %q", migrateEnforcedStatementTimeoutEnv, statementTimeoutRaw)
	}
	lockTimeoutMs, err := strconv.ParseInt(lockTimeoutRaw, 10, 64)
	if err != nil || lockTimeoutMs <= 0 {
		return nil, fmt.Errorf("%s must be a positive integer of milliseconds, got %q", migrateEnforcedLockTimeoutEnv, lockTimeoutRaw)
	}
	var attemptLockKey int64
	if attemptLockKeyRaw != "" {
		attemptLockKey, err = strconv.ParseInt(attemptLockKeyRaw, 10, 64)
		if err != nil || attemptLockKey == 0 {
			return nil, fmt.Errorf("%s must be a nonzero int64, got %q", migrateAttemptLockKeyEnv, attemptLockKeyRaw)
		}
	}
	return dbstartup.NewPoolWithEnforcedTimeouts(ctx, dbURL, connectTimeout, dbstartup.EnforcedTimeouts{
		StatementTimeout: time.Duration(statementTimeoutMs) * time.Millisecond,
		LockTimeout:      time.Duration(lockTimeoutMs) * time.Millisecond,
		OnNotice:         logMigrationNotice,
		AttemptLockKey:   attemptLockKey,
	})
}

// runMigrations applies (direction="up") or rolls back (direction="down")
// the given file list against the supplied pool, serialized through a
// Postgres session-level advisory lock so multiple concurrent runners
// (multi-replica startup, scale-up, manual migrate overlap) take turns
// instead of racing each other.
//
// It is safe to invoke concurrently from multiple goroutines or
// processes against the same database with the same options: every
// caller blocks on pg_advisory_lock, and once it is their turn the
// already-applied EXISTS check turns each finished migration into a
// no-op skip. See GitHub multica-ai/multica#3647 / MUL-2923.
func runMigrations(ctx context.Context, pool *pgxpool.Pool, opts runOptions) error {
	switch opts.Direction {
	case "up", "down":
		// ok
	default:
		return fmt.Errorf("invalid direction %q (want \"up\" or \"down\")", opts.Direction)
	}

	table := opts.SchemaMigrationsTable
	if table == "" {
		table = defaultSchemaMigrationsTable
	}
	tableIdent, err := quoteQualifiedIdentifier(table)
	if err != nil {
		return fmt.Errorf("invalid schema migrations table %q: %w", table, err)
	}
	lockKey := opts.AdvisoryLockKey
	if lockKey == 0 {
		lockKey = migrationAdvisoryLockKey
	}

	// pg_advisory_lock is scoped to a single session, so we must pin one
	// *pgxpool.Conn for the whole run — calling pool.Exec would attach the
	// lock to a random connection that pgxpool could hand back out before
	// the loop finishes, making the lock effectively a no-op. We use the
	// blocking pg_advisory_lock (not pg_try_*) so a late-arriving runner
	// queues behind the current one instead of crash-looping; once it
	// acquires the lock the EXISTS checks below turn finished migrations
	// into no-op skips.
	//
	// We deliberately do NOT wrap the loop in a single transaction: the
	// repo already ships migrations using CREATE INDEX CONCURRENTLY,
	// which Postgres rejects inside a transaction block.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockKey); err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	// Best-effort explicit unlock on the success path. On error returns
	// the defer still runs; on os.Exit error paths in main() it does not,
	// but session-level advisory locks are released automatically when
	// the connection closes at process exit, so the next runner is never
	// permanently blocked.
	defer func() {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", lockKey); err != nil {
			slog.Warn("failed to release migration advisory lock", "error", err)
		}
	}()

	// Create migrations tracking table.
	if _, err := conn.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`, tableIdent)); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}

	contractsIdent, err := contractsTableIdentifier(table)
	if err != nil {
		return fmt.Errorf("invalid schema contracts table for %q: %w", table, err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			version TEXT PRIMARY KEY,
			attempt_id TEXT,
			snapshot_tables TEXT,
			restore TEXT,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`, contractsIdent)); err != nil {
		return fmt.Errorf("create contracts table: %w", err)
	}

	existsSQL := fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM %s WHERE version = $1)", tableIdent)
	insertSQL := fmt.Sprintf("INSERT INTO %s (version) VALUES ($1)", tableIdent)
	deleteSQL := fmt.Sprintf("DELETE FROM %s WHERE version = $1", tableIdent)

	for _, file := range opts.Files {
		version := migrations.ExtractVersion(file)

		var exists bool
		if err := conn.QueryRow(ctx, existsSQL, version).Scan(&exists); err != nil {
			return fmt.Errorf("check migration %q: %w", version, err)
		}

		if opts.Direction == "up" {
			if exists {
				if err := verifyRequiredConcurrentIndex(ctx, conn, version); err != nil {
					return fmt.Errorf("verify recorded migration %q: %w", version, err)
				}
				fmt.Printf("  skip  %s (already applied)\n", version)
				continue
			}
		} else {
			if !exists {
				fmt.Printf("  skip  %s (not applied)\n", version)
				continue
			}
		}

		sql, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("read migration %q: %w", file, err)
		}

		contract, err := classifyContract(ctx, conn, opts, file, version, string(sql), contractsIdent)
		if err != nil {
			return err
		}

		// Run any pre-migration hook before the SQL file. Hooks
		// receive the *pgxpool.Pool (not the loop's pinned conn), so
		// they can acquire other session-level locks without
		// colliding with migrationAdvisoryLockKey. Hook failures
		// abort the run before schema_migrations is updated, so the
		// same version retries cleanly on the next invocation.
		if hook, ok := opts.Hooks[version]; ok && hook != nil {
			slog.Info("running pre-migration hook", "version", version, "direction", opts.Direction)
			if err := hook(ctx, pool); err != nil {
				return fmt.Errorf("pre-migration hook for %q (%s): %w", version, opts.Direction, err)
			}
		}

		if contract != nil {
			if err := applyContract(ctx, conn, opts, version, string(sql), contract, tableIdent, contractsIdent); err != nil {
				return err
			}
			fmt.Printf("  %s  %s (contract)\n", opts.Direction, version)
			continue
		}

		applySQL := true
		conditionReason := ""
		if condition, ok := opts.Conditions[version]; ok && condition != nil {
			applySQL, conditionReason, err = condition(ctx, conn)
			if err != nil {
				return fmt.Errorf("evaluate migration condition for %q (%s): %w", version, opts.Direction, err)
			}
		}

		if applySQL {
			if _, err := conn.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("apply migration %q: %w", file, err)
			}
		}

		if opts.Direction == "up" {
			if err := verifyRequiredConcurrentIndex(ctx, conn, version); err != nil {
				return fmt.Errorf("verify migration %q before recording: %w", version, err)
			}
			_, err = conn.Exec(ctx, insertSQL, version)
		} else {
			_, err = conn.Exec(ctx, deleteSQL, version)
		}
		if err != nil {
			return fmt.Errorf("record migration %q: %w", version, err)
		}

		if applySQL {
			fmt.Printf("  %s  %s\n", opts.Direction, version)
		} else {
			fmt.Printf("  %s  %s (SQL skipped: %s)\n", opts.Direction, version, conditionReason)
		}
	}

	return nil
}

// quoteQualifiedIdentifier safely quotes either an unqualified table
// name ("foo") or a schema-qualified name ("schema.foo") for embedding
// into a SQL statement. Postgres does not let parametrized queries
// supply identifiers, so we have to interpolate, but pgx.Identifier
// does the right escaping (double-quotes, embedded-quote handling).
//
// The accepted shape is exactly one or two dot-separated components.
// Names containing more than one dot are rejected outright rather than
// silently sanitized into a "schema"."b.c" reference, which is valid
// SQL but almost certainly not what the caller meant.
func quoteQualifiedIdentifier(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("empty identifier")
	}
	parts := strings.Split(name, ".")
	if len(parts) > 2 {
		return "", fmt.Errorf("identifier %q has more than one dot; only schema.table is supported", name)
	}
	for _, p := range parts {
		if p == "" {
			return "", fmt.Errorf("empty component in %q", name)
		}
	}
	return pgx.Identifier(parts).Sanitize(), nil
}

// refuseDuplicateActiveChatTasks stops migration 962 when any DM already has
// more than one active task. It lists each offending chat_session_id with its
// task ids and statuses, and changes nothing.
func refuseDuplicateActiveChatTasks(ctx context.Context, pool *pgxpool.Pool) error {
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('agent_task_queue') IS NOT NULL`).Scan(&exists); err != nil {
		return fmt.Errorf("inspect agent_task_queue: %w", err)
	}
	if !exists {
		return nil
	}
	rows, err := pool.Query(ctx, `
		SELECT chat_session_id::text, count(*), string_agg(id::text || ':' || status, ', ' ORDER BY created_at, id)
		FROM agent_task_queue
		WHERE chat_session_id IS NOT NULL
		  AND status IN ('dispatched', 'waiting_local_directory', 'running')
		GROUP BY chat_session_id
		HAVING count(*) > 1
		ORDER BY chat_session_id
	`)
	if err != nil {
		return fmt.Errorf("count duplicate active chat tasks: %w", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var chatSessionID, tasks string
		var count int
		if err := rows.Scan(&chatSessionID, &count, &tasks); err != nil {
			return fmt.Errorf("scan duplicate active chat tasks: %w", err)
		}
		lines = append(lines, fmt.Sprintf("chat_session_id=%s active=%d tasks=[%s]", chatSessionID, count, tasks))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read duplicate active chat tasks: %w", err)
	}
	if len(lines) > 0 {
		return fmt.Errorf("%d DM(s) have more than one active task; resolve them (no automatic cleanup) and re-run:\n%s",
			len(lines), strings.Join(lines, "\n"))
	}
	return nil
}
