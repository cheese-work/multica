-- Workspace deletion is application-owned. These statements form a fixed,
-- bottom-up deletion plan; the legacy foreign keys remain only as a
-- compatibility safety net during the expand phase.

-- name: DeleteProviderBreakersForWorkspace :exec
-- Provider breaker state is workspace-owned; remove it explicitly before the
-- workspace row instead of relying on the legacy FK cascade.
DELETE FROM provider_breaker WHERE workspace_id = $1;

-- name: DeleteProviderBreakerAuditForWorkspace :exec
DELETE FROM provider_breaker_audit WHERE workspace_id = $1;

-- name: SetWorkspaceTeardownMode :exec
-- The setting is transaction-local. Migration 242 makes only the three DELETE
-- dirty triggers skip their per-row work while this flag is on.
SELECT set_config('multica.workspace_teardown', 'on', true);

-- name: DeleteUnlockedWorkspaceUsageRollups :exec
-- Removes the workspace's hourly usage rollup rows without waiting on the
-- rollup. A rollup tick holds global advisory lock 4246 and the rows it is
-- recomputing for as long as the tick runs, which can be minutes, so the
-- teardown takes neither: rows a tick holds right now are skipped. Those rows,
-- and any a tick that overlapped this delete writes back after it commits, are
-- removed by the final workspace object purge pass
-- (DeleteWorkspaceUsageRollupLeftovers).
--
-- ctid is stable here: every row the subqueries return is locked FOR UPDATE by
-- this transaction until it commits.
WITH deleted_dirty AS (
    DELETE FROM task_usage_hourly_dirty
    WHERE ctid = ANY(ARRAY(
        SELECT dirty.ctid FROM task_usage_hourly_dirty dirty
        WHERE dirty.workspace_id = $1
        FOR UPDATE SKIP LOCKED
    ))
)
DELETE FROM task_usage_hourly
WHERE ctid = ANY(ARRAY(
    SELECT hourly.ctid FROM task_usage_hourly hourly
    WHERE hourly.workspace_id = $1
    FOR UPDATE SKIP LOCKED
));

-- name: LockWorkspaceTaskOwnerAgents :exec
-- The three LockWorkspaceTaskOwner* statements are a write fence, not a lookup —
-- they deliberately return nothing, so a workspace with a huge owner set costs
-- the API process no memory at all.
--
-- agent_task_queue has no workspace_id, so a task becomes this workspace's
-- problem through agent_id, issue_id or runtime_id — and inserting such a task
-- requires FOR KEY SHARE on the referenced owner row, which conflicts with
-- FOR UPDATE. Holding these locks for the rest of the teardown transaction
-- therefore blocks any enqueue (or reassignment) that would add a task to this
-- workspace after we have swept it, which row locks on the tasks alone cannot
-- do. Same technique the handler already uses on the workspace row to keep
-- CreateChatSession out of the delete window.
--
-- This fence is defence in depth, not the only guarantee: deleteWorkspaceTasks
-- re-verifies every owner after sweeping it and fails closed if tasks keep
-- appearing, so teardown does not silently leak rows even if the fence is ever
-- weakened (for example by removing the legacy FKs this one leans on).
SELECT 1 FROM agent WHERE agent.workspace_id = $1 FOR UPDATE;

-- name: LockWorkspaceTaskOwnerIssues :exec
SELECT 1 FROM issue WHERE issue.workspace_id = $1 FOR UPDATE;

-- name: LockWorkspaceTaskOwnerRuntimes :exec
SELECT 1 FROM agent_runtime WHERE agent_runtime.workspace_id = $1 FOR UPDATE;

-- name: ListWorkspaceAgentIDFirstPage :many
-- First page of the same walk. Split from the keyset query rather than seeded
-- with the all-zero uuid, because that value is itself a valid uuid: a row whose
-- id happened to be all zeros would be skipped forever by `id > $2`.
SELECT id FROM agent
WHERE agent.workspace_id = $1
ORDER BY id
LIMIT $2;

-- name: ListWorkspaceAgentIDPage :many
-- Owner enumeration in bounded, keyset-paged chunks. The rows are already locked
-- by LockWorkspaceTaskOwnerAgents above; this only walks them.
--
-- Keyset on id, not on a natural key: the cursor column must be immutable, and
-- renaming an agent mid-teardown would otherwise let it sort behind the cursor
-- and escape the sweep. Uses idx_agent_workspace_id_keyset (migration 281), which
-- exists so this page does not sort the whole owner set.
SELECT id FROM agent
WHERE agent.workspace_id = $1 AND id > $2
ORDER BY id
LIMIT $3;

-- name: ListWorkspaceIssueIDFirstPage :many
-- First page of the same walk. Split from the keyset query rather than seeded
-- with the all-zero uuid, because that value is itself a valid uuid: a row whose
-- id happened to be all zeros would be skipped forever by `id > $2`.
SELECT id FROM issue
WHERE issue.workspace_id = $1
ORDER BY id
LIMIT $2;

-- name: ListWorkspaceIssueIDPage :many
-- Uses idx_issue_workspace_id_keyset (migration 282).
SELECT id FROM issue
WHERE issue.workspace_id = $1 AND id > $2
ORDER BY id
LIMIT $3;

-- name: ListWorkspaceRuntimeIDFirstPage :many
-- First page of the same walk. Split from the keyset query rather than seeded
-- with the all-zero uuid, because that value is itself a valid uuid: a row whose
-- id happened to be all zeros would be skipped forever by `id > $2`.
SELECT id FROM agent_runtime
WHERE agent_runtime.workspace_id = $1
ORDER BY id
LIMIT $2;

-- name: ListWorkspaceRuntimeIDPage :many
-- Uses idx_agent_runtime_workspace_id_keyset (migration 283).
SELECT id FROM agent_runtime
WHERE agent_runtime.workspace_id = $1 AND id > $2
ORDER BY id
LIMIT $3;

-- name: ListTaskIDsByAgentFirstPage :many
-- First page of the same walk; see ListWorkspaceAgentIDFirstPage for why this is
-- a separate query rather than a zero-uuid cursor, and ListTaskIDsByAgentPage for
-- the single-key / keyset rationale.
SELECT id FROM agent_task_queue
WHERE agent_id = $1
ORDER BY id
LIMIT $2;

-- name: ListTaskIDsByAgentPage :many
-- One owner key per call, one keyset-paged chunk per call.
--
-- Single-key equality is deliberate. All three ownership paths must stay (nothing
-- enforces that a task's agent/runtime/issue share a workspace), but expressing
-- them as `OR agent_id IN (subquery) OR …` — or as a UNION of joins, or as
-- `= ANY($1::uuid[])` over a whole workspace's agents — makes the planner
-- estimate a proportional share of the global table and fall back to a Seq Scan
-- on agent_task_queue. A single-key equality is the only form whose row estimate
-- stays small enough to be index-driven regardless of how the workspace's tasks
-- are distributed (MUL-5999).
--
-- `id > $2 ORDER BY id LIMIT $3` against idx_agent_task_queue_agent_id_keyset
-- (migration 278) bounds the SCAN, not just the result: each page is an index
-- range scan that starts where the previous one stopped. Bounding only the result
-- — `ORDER BY id LIMIT n` against the (agent_id, status) index — puts a Sort over
-- the agent's entire task set in front of every page, so a busy agent costs
-- roughly O(N² / page) for the sweep.
--
-- The page takes no row lock. Locking the run rows before the issues they touch
-- inverts the order of AuthorizeElevatedOp (issue, then run), so the sweep locks
-- the issues of the page first and then the rows, through LockTaskBatch.
SELECT id FROM agent_task_queue
WHERE agent_id = $1 AND id > $2
ORDER BY id
LIMIT $3;

-- name: ListIssueOwnersWithTasks :many
-- Screen a bounded, already-fenced owner page on the server. The lateral
-- limit keeps each probe a single issue_id lookup instead of estimating a
-- join over all tasks. This is a hint only: the sweep still rechecks and locks
-- tasks before deletion, so a task that moved away is never deleted here.
SELECT owner.id::uuid AS id
FROM unnest(@issue_ids::uuid[]) AS owner(id)
CROSS JOIN LATERAL (
    SELECT 1 FROM agent_task_queue WHERE issue_id = owner.id LIMIT 1
) AS task
ORDER BY owner.id;

-- name: ListTaskIDsByIssueFirstPage :many
-- First page of the same walk; see ListWorkspaceAgentIDFirstPage for why this is
-- a separate query rather than a zero-uuid cursor, and ListTaskIDsByAgentPage for
-- the single-key / keyset rationale.
SELECT id FROM agent_task_queue
WHERE issue_id = $1
ORDER BY id
LIMIT $2;

-- name: ListTaskIDsByIssuePage :many
-- Uses idx_agent_task_queue_issue_id_keyset (migration 279). See
-- ListTaskIDsByAgentPage for the single-key / keyset rationale.
SELECT id FROM agent_task_queue
WHERE issue_id = $1 AND id > $2
ORDER BY id
LIMIT $3;

-- name: ListTaskIDsByRuntimeFirstPage :many
-- First page of the same walk; see ListWorkspaceAgentIDFirstPage for why this is
-- a separate query rather than a zero-uuid cursor, and ListTaskIDsByAgentPage for
-- the single-key / keyset rationale.
SELECT id FROM agent_task_queue
WHERE runtime_id = $1
ORDER BY id
LIMIT $2;

-- name: ListTaskIDsByRuntimePage :many
-- Uses idx_agent_task_queue_runtime_id (migration 273, (runtime_id, id)); before
-- it every runtime_id index was partial, so this path had none at all. See
-- ListTaskIDsByAgentPage for the single-key / keyset rationale.
SELECT id FROM agent_task_queue
WHERE runtime_id = $1 AND id > $2
ORDER BY id
LIMIT $3;

-- name: ListIssueIDsOfTaskBatch :many
-- Issues the deletion of a task batch touches: the issue of each task and the
-- issue of each child that names a task as parent. Nulling parent_task_id re-runs
-- the taint inheritance trigger on each child, whose issue-taint trigger locks the
-- child's issue FOR NO KEY UPDATE. Ascending, so callers can lock in this order.
SELECT t.issue_id AS id
FROM (
    SELECT p.issue_id FROM agent_task_queue p
    WHERE p.id = ANY(@task_ids::uuid[])
    UNION
    SELECT c.issue_id FROM agent_task_queue c
    WHERE c.parent_task_id = ANY(@task_ids::uuid[])
) t
WHERE t.issue_id IS NOT NULL
ORDER BY t.issue_id;

-- name: LockIssuesByID :exec
-- AuthorizeElevatedOp takes the issue lock first and then waits on the run row, so
-- teardown takes the issue locks before any run row it deletes or updates, or
-- Postgres aborts one side (40P01). Ascending id, so two teardowns cannot cross.
SELECT 1 FROM issue i
WHERE i.id = ANY(@issue_ids::uuid[])
ORDER BY i.id
FOR NO KEY UPDATE OF i;

-- name: LockTaskBatch :many
-- Locks the rows of one task page, after the issues of the page are locked. Under
-- READ COMMITTED PostgreSQL re-checks the WHERE clause after acquiring each lock:
-- a task a concurrent committed UPDATE has already moved to another owner no
-- longer matches and is skipped, and a row that is gone is not returned. A task
-- we did lock cannot be moved away before we delete it. The owner id is that of
-- the agent, issue or runtime the page was listed for; the three id spaces are
-- disjoint.
SELECT q.id FROM agent_task_queue q
WHERE q.id = ANY(@task_ids::uuid[])
  AND (q.agent_id = @owner_id OR q.issue_id = @owner_id OR q.runtime_id = @owner_id)
ORDER BY q.id
FOR UPDATE OF q;

-- name: DetachTaskBatchReferences :exec
-- Break inbound references to a task batch before deleting it, in the
-- application layer rather than through the FKs' ON DELETE SET NULL. Both
-- referencing columns are indexed (idx_agent_task_queue_parent from migration
-- 055, idx_autopilot_run_task_id from migration 277) so this stays a per-batch
-- index scan instead of the per-row full scan the FK action would do.
--
-- Kept separate from DeleteTaskBatch: a task can be both a member of the batch
-- and the parent of another member, and updating plus deleting the same row
-- inside one statement is not well defined.
WITH detached_runs AS (
    UPDATE autopilot_run
    SET task_id = NULL
    WHERE task_id = ANY(@task_ids::uuid[])
)
UPDATE agent_task_queue
SET parent_task_id = NULL
WHERE parent_task_id = ANY(@task_ids::uuid[]);

-- name: DeleteTaskBatch :exec
-- Deletes one bounded batch of tasks together with everything that hangs off
-- them, every arm keyed by task_id against an existing index, then the task rows
-- by primary key. The legacy FK cascades stay a safety net only: this statement
-- is what actually removes the rows, so teardown keeps working when they go.
WITH
batch AS MATERIALIZED (
    SELECT id FROM unnest(@task_ids::uuid[]) AS t(id)
),
deleted_task_usage AS (
    DELETE FROM task_usage WHERE task_id IN (SELECT id FROM batch)
),
deleted_task_messages AS (
    DELETE FROM task_message WHERE task_id IN (SELECT id FROM batch)
),
deleted_silence_alert_receipts AS (
    DELETE FROM silence_alert_receipt WHERE task_id IN (SELECT id FROM batch)
),
deleted_task_tokens AS (
    DELETE FROM task_token WHERE task_id IN (SELECT id FROM batch)
),
deleted_task_supplements AS (
    DELETE FROM task_supplement WHERE task_id IN (SELECT id FROM batch)
),
deleted_task_supplement_capabilities AS (
    DELETE FROM task_supplement_capability WHERE task_id IN (SELECT id FROM batch)
),
deleted_task_pr_event_deliveries AS (
    DELETE FROM task_pr_event_delivery WHERE task_id IN (SELECT id FROM batch)
),
deleted_task_pr_event_capabilities AS (
    DELETE FROM task_pr_event_capability WHERE task_id IN (SELECT id FROM batch)
),
deleted_channel_outbound_cards AS (
    DELETE FROM channel_outbound_card_message WHERE task_id IN (SELECT id FROM batch)
),
deleted_lark_outbound_cards AS (
    DELETE FROM lark_outbound_card_message WHERE task_id IN (SELECT id FROM batch)
),
deleted_channel_task_deliveries AS (
    DELETE FROM channel_task_delivery WHERE task_id IN (SELECT id FROM batch)
),
deleted_draft_restores AS (
    DELETE FROM chat_draft_restore WHERE task_id IN (SELECT id FROM batch)
),
deleted_task_context_receipts AS (
    DELETE FROM task_context_receipt WHERE task_id IN (SELECT id FROM batch)
)
DELETE FROM agent_task_queue WHERE id IN (SELECT id FROM batch);

-- name: DeleteWorkspaceIssueFeedBatch :exec
-- One page of the workspace's issue activity and inbox rows, deleted before the
-- teardown transaction (see purgeWorkspaceBulkData). Both tables are leaves —
-- nothing references their rows — so a page can go on its own, and each uses its
-- issue_id index; neither has one on workspace_id. Rows without an issue are
-- left to DeleteWorkspaceLeafData.
WITH deleted_activity AS (
    DELETE FROM activity_log
    WHERE activity_log.issue_id = ANY(@issue_ids::uuid[])
      AND activity_log.workspace_id = @workspace_id
)
DELETE FROM inbox_item
WHERE inbox_item.issue_id = ANY(@issue_ids::uuid[])
  AND inbox_item.workspace_id = @workspace_id;

-- name: DeleteTaskTokensByAgent :exec
-- The third explicit task_token path. workspace_id (in DeleteWorkspaceLeafData)
-- and task_id (in DeleteTaskBatch) do not cover a token whose own workspace_id
-- points at a neighbour while its agent lives here, and teardown must not fall
-- back on the agent_id cascade for it. Uses idx_task_token_agent_id
-- (migration 275); one agent key per call for the same planner reason as
-- ListTaskIDsByAgentBatch.
DELETE FROM task_token WHERE agent_id = $1;

-- name: PrepareWorkspaceDeletionLinks :exec
-- Break self-references and the task/run cycle explicitly before deleting
-- either side. This keeps their ordering in the application-owned graph
-- instead of relying on ON DELETE SET NULL actions.
--
-- The task half of this step now lives in DetachTaskBatchReferences, which runs
-- once per bounded batch instead of once for a whole workspace's task set.
WITH
detached_comments AS (
    UPDATE comment
    SET parent_id = NULL
    WHERE comment.workspace_id = $1
      AND parent_id IS NOT NULL
),
detached_issues AS (
    UPDATE issue
    SET parent_issue_id = NULL
    WHERE issue.workspace_id = $1
      AND parent_issue_id IS NOT NULL
)
UPDATE webhook_delivery
SET replayed_from_delivery_id = NULL
WHERE webhook_delivery.workspace_id = $1
  AND replayed_from_delivery_id IS NOT NULL;

-- name: DeleteWorkspaceLeafData :exec
-- Everything task-keyed moved to DeleteTaskBatch, which runs in bounded batches
-- before this step; what is left is keyed by the workspace or by one of the
-- workspace-scoped id sets below.
WITH
ws_agents AS MATERIALIZED (
    SELECT id FROM agent WHERE workspace_id = $1
),
ws_issues AS MATERIALIZED (
    SELECT id FROM issue WHERE workspace_id = $1
),
ws_labels AS MATERIALIZED (
    SELECT id FROM issue_label WHERE workspace_id = $1
),
ws_skills AS MATERIALIZED (
    SELECT id FROM skill WHERE workspace_id = $1
),
ws_squads AS MATERIALIZED (
    SELECT id FROM squad WHERE workspace_id = $1
),
ws_sessions AS MATERIALIZED (
    SELECT id FROM chat_session WHERE workspace_id = $1
),
ws_autopilots AS MATERIALIZED (
    SELECT id FROM autopilot WHERE workspace_id = $1
),
ws_github_prs AS MATERIALIZED (
    SELECT id FROM github_pull_request WHERE workspace_id = $1
),
ws_vcs_prs AS MATERIALIZED (
    SELECT id FROM vcs_pull_request WHERE workspace_id = $1
),
ws_vcs_connections AS MATERIALIZED (
    SELECT id FROM vcs_connection WHERE workspace_id = $1
),
ws_channel_installations AS MATERIALIZED (
    SELECT id FROM channel_installation WHERE workspace_id = $1
),
ws_lark_installations AS MATERIALIZED (
    SELECT id FROM lark_installation WHERE workspace_id = $1
),
-- One of three explicit task_token paths. This is the workspace-keyed one;
-- DeleteTaskBatch covers task_id and DeleteTaskTokensByAgent covers agent_id, so
-- a token whose workspace_id points at a neighbour while its task or agent lives
-- here is still removed by this teardown rather than by the FK cascade. The
-- former single statement combined all three with OR, which cost a full scan of
-- task_token (MUL-5999); split, each path is an index scan.
deleted_task_tokens AS (
    DELETE FROM task_token
    WHERE workspace_id = $1
),
deleted_orphan_task_supplements AS (
    DELETE FROM task_supplement WHERE workspace_id = $1
),
deleted_orphan_task_supplement_capabilities AS (
    DELETE FROM task_supplement_capability WHERE workspace_id = $1
),
deleted_chat_task_supplements AS (
    DELETE FROM chat_task_supplement WHERE workspace_id = $1
),
-- CHE-7278 S1: migration 99zzz00 keeps the fork's table for restore. No FK, so
-- only this delete removes a torn-down workspace's rows from it.
deleted_chat_task_supplement_forks AS (
    DELETE FROM chat_task_supplement_fork_875 WHERE workspace_id = $1
),
deleted_orphan_task_pr_event_deliveries AS (
    DELETE FROM task_pr_event_delivery WHERE workspace_id = $1
),
deleted_orphan_task_pr_event_capabilities AS (
    DELETE FROM task_pr_event_capability WHERE workspace_id = $1
),
deleted_orphan_task_context_receipts AS (
    DELETE FROM task_context_receipt WHERE workspace_id = $1
),
deleted_attachments AS (
    DELETE FROM attachment WHERE workspace_id = $1
),
deleted_channel_outbound_cards AS (
    DELETE FROM channel_outbound_card_message
    WHERE chat_session_id IN (SELECT id FROM ws_sessions)
),
deleted_lark_outbound_cards AS (
    DELETE FROM lark_outbound_card_message
    WHERE chat_session_id IN (SELECT id FROM ws_sessions)
),
deleted_chat_submission_receipts AS (
    DELETE FROM chat_submission_receipt WHERE chat_submission_receipt.workspace_id = $1
),
deleted_draft_restores AS (
    DELETE FROM chat_draft_restore
    WHERE chat_session_id IN (SELECT id FROM ws_sessions)
),
deleted_chat_wakeups AS (
    DELETE FROM chat_wakeup WHERE workspace_id = $1
),
-- The reversible fork conversion keeps a full copy for the migration's down
-- path. Workspace teardown still erases that copy with the source workspace.
deleted_chat_wakeup_fork_saved AS (
    DELETE FROM chat_wakeup_fork_saved WHERE workspace_id = $1
),
-- Same no-FK chore as chat_draft_restore above. Matched on workspace_id rather
-- than the session set because that column exists precisely so this statement
-- does not have to join through chat_session, which it deletes in this same CTE.
deleted_agent_builder_drafts AS (
    DELETE FROM agent_builder_draft WHERE workspace_id = $1
),
deleted_github_dispatch_halts AS (
    DELETE FROM github_dispatch_halt WHERE workspace_id = $1
),
deleted_github_dispatch_halt_audits AS (
    DELETE FROM github_dispatch_halt_audit WHERE workspace_id = $1
),
-- CHE-3045 L5b wait episodes: workspace-owned leaf, no FK.
deleted_decision_waits AS (
    DELETE FROM decision_wait WHERE workspace_id = $1
),
-- CHE-3284 config-sync enrollment: workspace-owned leaf, no FK.
deleted_config_sync AS (
    DELETE FROM workspace_config_sync WHERE workspace_id = $1
),
-- CHE-3345 ask guard events: workspace-owned leaf, no FK.
deleted_ask_guard_events AS (
    DELETE FROM ask_guard_event WHERE workspace_id = $1
),
-- CHE-3628 shadow System 1 observations: workspace-owned leaf, no FK.
deleted_system1_observations AS (
    DELETE FROM system1_observation WHERE workspace_id = $1
),
-- CHE-4470 System 1 labels: workspace-owned leaf, no FK.
deleted_system1_labels AS (
    DELETE FROM system1_label WHERE workspace_id = $1
),
-- CHE-4471 System 1 predictions: workspace-owned leaf, no FK.
deleted_system1_predictions AS (
    DELETE FROM system1_prediction WHERE workspace_id = $1
),
-- CHE-4473 System 1 served label samples: workspace-owned leaf, no FK.
deleted_system1_label_samples AS (
    DELETE FROM system1_label_sample WHERE workspace_id = $1
),
-- CHE-4474 System 1 epochs: workspace-owned leaf, no FK.
deleted_system1_epochs AS (
    DELETE FROM system1_epoch WHERE workspace_id = $1
),
-- CHE-4273 CI failure watcher: workspace-owned leaves, no FK. The two gh_*
-- budget tables are per App installation, have no workspace_id, and stay.
deleted_ci_watch_configs AS (
    DELETE FROM ci_watch_config WHERE workspace_id = $1
),
deleted_ci_watch_config_audits AS (
    DELETE FROM ci_watch_config_audit WHERE workspace_id = $1
),
deleted_ci_failure_events AS (
    DELETE FROM ci_failure_event WHERE workspace_id = $1
),
deleted_ci_watch_actions AS (
    DELETE FROM ci_watch_action WHERE workspace_id = $1
),
deleted_ci_signature_owners AS (
    DELETE FROM ci_signature_owner WHERE workspace_id = $1
),
deleted_ci_flake_increments AS (
    DELETE FROM ci_flake_increment WHERE workspace_id = $1
),
-- CHE-4279 storm-breaker event log: workspace-owned leaf, no FK.
deleted_ci_watch_events AS (
    DELETE FROM ci_watch_event WHERE workspace_id = $1
),
-- CHE-11685 ciwatch decoupled observation store: workspace-owned leaf, no FK.
deleted_ci_events AS (
    DELETE FROM ci_event WHERE workspace_id = $1
),
-- CHE-11903 load-smoothing hourly rollups: workspace-owned leaf, no FK.
deleted_load_smoothing_hourly_rollups AS (
    DELETE FROM load_smoothing_hourly_rollup WHERE workspace_id = $1
),
deleted_comment_reactions AS (
    DELETE FROM comment_reaction WHERE workspace_id = $1
),
deleted_comment_supersessions AS (
    DELETE FROM comment_supersession WHERE workspace_id = $1
),
deleted_comment_idempotency_receipts AS (
    DELETE FROM comment_idempotency_receipt WHERE comment_idempotency_receipt.workspace_id = $1
),
deleted_issue_reactions AS (
    DELETE FROM issue_reaction WHERE workspace_id = $1
),
-- CHE-488 durable stage-completion-wake bookkeeping (stage_generation,
-- stage_completion_wake). Deleted before the parent issues below so neither
-- statement depends on FK cascade ordering.
deleted_stage_completion_wakes AS (
    DELETE FROM stage_completion_wake WHERE workspace_id = $1
),
deleted_stage_generations AS (
    DELETE FROM stage_generation WHERE workspace_id = $1
),
-- CHE-1126 gateway-recovery claim ledger: workspace-owned leaf; the FK cascades
-- too, the explicit delete keeps teardown independent of FK ordering.
deleted_recovery_claims AS (
    DELETE FROM recovery_claim WHERE workspace_id = $1
),
-- CHE-2297 run-budget notice claims: workspace-owned leaf, no FK.
deleted_run_budget_notices AS (
    DELETE FROM run_budget_notice WHERE workspace_id = $1
),
-- CHE-2798 run-budget refusals: workspace-owned leaf, no FK.
deleted_run_budget_refusals AS (
    DELETE FROM run_budget_refusal WHERE workspace_id = $1
),
-- CHE-2297 L2a run-budget ledger: workspace-owned leaf, no FK.
deleted_issue_run_budget_entries AS (
    DELETE FROM issue_run_budget_entry WHERE workspace_id = $1
),
-- CHE-2489 run capability grants: workspace-owned leaf, no FK.
deleted_run_capability_grants AS (
    DELETE FROM run_capability_grant WHERE workspace_id = $1
),
-- CHE-2509 elevated-read snapshot approvals: workspace-owned leaf, no FK.
deleted_read_snapshot_approvals AS (
    DELETE FROM read_snapshot_approval WHERE workspace_id = $1
),
-- CHE-2490 protected-path policies: workspace-owned leaf, no FK.
deleted_protected_path_policies AS (
    DELETE FROM protected_path_policy WHERE workspace_id = $1
),
-- CHE-13172 pending protected-path policy changes: workspace-owned leaf, no FK.
deleted_protected_path_policy_changes AS (
    DELETE FROM protected_path_policy_change WHERE workspace_id = $1
),
-- CHE-2510 elevation state and authorized operations: workspace-owned leaves, no FK.
deleted_task_elevations AS (
    DELETE FROM task_elevation WHERE workspace_id = $1
),
deleted_elevated_ops AS (
    DELETE FROM elevated_op WHERE workspace_id = $1
),
-- CHE-2514 issue taint and its clear audit: workspace-owned leaves, no FK.
deleted_issue_taints AS (
    DELETE FROM issue_taint WHERE workspace_id = $1
),
deleted_issue_taint_clears AS (
    DELETE FROM issue_taint_clear WHERE workspace_id = $1
),
deleted_issue_run_taints AS (
    DELETE FROM issue_run_taint WHERE workspace_id = $1
),
-- CHE-12141 runtime-recovery wake claims: workspace-owned leaf, no FK.
deleted_runtime_recovery_wakes AS (
    DELETE FROM runtime_recovery_wake WHERE workspace_id = $1
),
-- CHE-12263 GitHub rate-limit resume rows: workspace-owned leaf, no FK.
deleted_github_rate_limit_resumes AS (
    DELETE FROM github_rate_limit_resume WHERE workspace_id = $1
),
-- CHE-12428 GitHub repository ID bindings: workspace-owned leaf, no FK.
deleted_workspace_github_repos AS (
    DELETE FROM workspace_github_repo WHERE workspace_id = $1
),
-- CHE-12196 liveness reconcile counters: workspace-owned leaf, no FK.
deleted_liveness_reconciles AS (
    DELETE FROM liveness_reconcile WHERE workspace_id = $1
),
deleted_issue_checkpoints AS (
    DELETE FROM issue_checkpoint WHERE workspace_id = $1
),
-- CHE-1862 vote-gate ledger: workspace-owned, a leaf with no dependents.
deleted_governed_vote_records AS (
    DELETE FROM governed_vote_record WHERE workspace_id = $1
),
-- CHE-3490 single-use PASS receipts: workspace-owned leaf, no dependents.
deleted_governed_pass_receipts AS (
    DELETE FROM governed_pass_receipt WHERE workspace_id = $1
),
-- CHE-1918 run-gate shadow ledger: workspace-owned, a leaf with no dependents
-- and no FK. Outlives issues and receipts; goes with the workspace.
deleted_run_gate_events AS (
    DELETE FROM run_gate_event WHERE workspace_id = $1
),
-- CHE-2147 webhook-fed GitHub Actions run/job mirror: workspace-owned leaves
-- with no dependents and no FK.
deleted_github_workflow_runs AS (
    DELETE FROM github_workflow_run WHERE workspace_id = $1
),
deleted_github_workflow_jobs AS (
    DELETE FROM github_workflow_job WHERE workspace_id = $1
),
-- CHE-685 Jev governance routing receipts: workspace-owned observation
-- history, same leaf shape as issue_checkpoint above (no dependents, no FK).
deleted_governance_receipts AS (
    DELETE FROM governance_receipt WHERE workspace_id = $1
),
deleted_governance_budget_outbox AS (
    DELETE FROM governance_budget_outbox WHERE workspace_id = $1
),
deleted_governance_budget_journal AS (
    DELETE FROM governance_budget_journal WHERE workspace_id = $1
),
deleted_governance_budget_reservations AS (
    DELETE FROM governance_budget_reservation WHERE workspace_id = $1
),
deleted_governance_budget_roots AS (
    DELETE FROM governance_budget_root WHERE workspace_id = $1
),
deleted_governance_budget_windows AS (
    DELETE FROM governance_budget_window WHERE workspace_id = $1
),
deleted_governance_concurrency_holds AS (
    DELETE FROM governance_concurrency_hold WHERE workspace_id = $1
),
deleted_governance_concurrency_guards AS (
    DELETE FROM governance_concurrency_guard WHERE workspace_id = $1
),
-- CHE-714 Jev provider credentials are workspace-owned encrypted material.
-- Keep the explicit application teardown (rather than an FK cascade) in this
-- transaction so it commits or rolls back with the workspace row.
deleted_governance_jev_credentials AS (
    DELETE FROM governance_jev_credential WHERE workspace_id = $1
),
deleted_governance_config_audit AS (
    DELETE FROM governance_workspace_config_audit WHERE workspace_id = $1
),
deleted_governance_configs AS (
    DELETE FROM governance_workspace_config WHERE workspace_id = $1
),
-- CHE-704 / C01 durable MJ cases and immutable captured evidence. These have
-- no database cascades by design, so every workspace-owned table is removed
-- explicitly before its workspace row.
deleted_governance_evaluation_sources AS (
    DELETE FROM governance_evaluation_source WHERE workspace_id = $1
),
deleted_governance_evaluations AS (
    DELETE FROM governance_evaluation WHERE workspace_id = $1
),
deleted_governance_attempts AS (
    DELETE FROM governance_attempt WHERE workspace_id = $1
),
deleted_governance_case_transitions AS (
    DELETE FROM governance_case_transition WHERE workspace_id = $1
),
deleted_governance_cases AS (
    DELETE FROM governance_case WHERE workspace_id = $1
),
-- CHE-755 provenance export audit rows: workspace-owned leaf, no dependents.
deleted_provenance_export_logs AS (
    DELETE FROM provenance_export_log WHERE workspace_id = $1
),
deleted_activity AS (
    DELETE FROM activity_log WHERE workspace_id = $1
),
deleted_inbox AS (
    DELETE FROM inbox_item WHERE workspace_id = $1
),
deleted_issue_blockers AS (
 DELETE FROM issue_blocker WHERE workspace_id=$1
),
deleted_issue_dependencies AS (
    DELETE FROM issue_dependency
    WHERE issue_id IN (SELECT id FROM ws_issues)
       OR depends_on_issue_id IN (SELECT id FROM ws_issues)
),
deleted_issue_subscribers AS (
    DELETE FROM issue_subscriber
    WHERE issue_id IN (SELECT id FROM ws_issues)
),
deleted_issue_labels AS (
    DELETE FROM issue_to_label
    WHERE issue_id IN (SELECT id FROM ws_issues)
       OR label_id IN (SELECT id FROM ws_labels)
),
deleted_agent_labels AS (
    DELETE FROM agent_to_label
    WHERE agent_id IN (SELECT id FROM ws_agents)
       OR label_id IN (SELECT id FROM ws_labels)
),
deleted_skill_labels AS (
    DELETE FROM skill_to_label
    WHERE skill_id IN (SELECT id FROM ws_skills)
       OR label_id IN (SELECT id FROM ws_labels)
),
deleted_issue_github_links AS (
    DELETE FROM issue_pull_request
    WHERE issue_id IN (SELECT id FROM ws_issues)
       OR pull_request_id IN (SELECT id FROM ws_github_prs)
),
deleted_issue_vcs_links AS (
    DELETE FROM issue_vcs_pull_request
    WHERE issue_id IN (SELECT id FROM ws_issues)
       OR pull_request_id IN (SELECT id FROM ws_vcs_prs)
),
deleted_issue_pr_automation AS (
    DELETE FROM issue_pr_automation WHERE workspace_id = $1
),
deleted_issue_pr_exclusions AS (
    DELETE FROM issue_pull_request_exclusion WHERE workspace_id = $1
),
deleted_issue_review_admissions AS (
    DELETE FROM issue_review_admission WHERE workspace_id = $1
),
deleted_agent_invocation_targets AS (
    DELETE FROM agent_invocation_target
    WHERE agent_id IN (SELECT id FROM ws_agents)
),
deleted_agent_runtime_pools AS (
    DELETE FROM agent_runtime_pool
    WHERE agent_id IN (SELECT id FROM ws_agents)
),
deleted_agent_presets AS (
    DELETE FROM agent_preset WHERE workspace_id = $1
),
deleted_workspace_presets AS (
    DELETE FROM workspace_preset WHERE workspace_id = $1
),
deleted_agent_skills AS (
    DELETE FROM agent_skill
    WHERE agent_id IN (SELECT id FROM ws_agents)
       OR skill_id IN (SELECT id FROM ws_skills)
),
deleted_skill_files AS (
    DELETE FROM skill_file
    WHERE skill_id IN (SELECT id FROM ws_skills)
),
deleted_daemon_connections AS (
    DELETE FROM daemon_connection
    WHERE agent_id IN (SELECT id FROM ws_agents)
),
deleted_squad_members AS (
    DELETE FROM squad_member
    WHERE squad_id IN (SELECT id FROM ws_squads)
),
deleted_project_resources AS (
    DELETE FROM project_resource WHERE workspace_id = $1
),
deleted_github_route_grants AS (
    DELETE FROM github_route_grant
    WHERE project_id IN (SELECT id FROM project WHERE workspace_id = $1)
),
deleted_autopilot_collaborators AS (
    DELETE FROM autopilot_collaborator
    WHERE autopilot_id IN (SELECT id FROM ws_autopilots)
),
deleted_autopilot_subscribers AS (
    DELETE FROM autopilot_subscriber
    WHERE autopilot_id IN (SELECT id FROM ws_autopilots)
),
deleted_webhook_deliveries AS (
    DELETE FROM webhook_delivery WHERE workspace_id = $1
),
-- CHE-2031 inbound workflow webhook guard: workspace-owned leaves with no FK.
-- Nonces carry no workspace_id, so they go through their endpoint.
deleted_workflow_webhook_nonces AS (
    DELETE FROM workflow_webhook_nonce
    WHERE endpoint_id IN (SELECT id FROM workflow_webhook_endpoint WHERE workspace_id = $1)
),
deleted_workflow_webhook_events AS (
    DELETE FROM workflow_webhook_event WHERE workspace_id = $1
),
deleted_workflow_webhook_endpoints AS (
    DELETE FROM workflow_webhook_endpoint WHERE workspace_id = $1
),
-- CHE-10255 gate evaluation evidence: workspace-owned, no FK.
deleted_workflow_gate_evaluations AS (
    DELETE FROM workflow_gate_evaluation WHERE workspace_id = $1
),
-- CHE-11539 workflow failover decisions: workspace-owned, no FK.
deleted_workflow_dispatch_decisions AS (
    DELETE FROM workflow_dispatch_decision WHERE workspace_id = $1
),
deleted_github_check_runs AS (
    DELETE FROM github_pull_request_check_run
    WHERE pr_id IN (SELECT id FROM ws_github_prs)
),
deleted_github_check_suites AS (
    DELETE FROM github_pull_request_check_suite
    WHERE pr_id IN (SELECT id FROM ws_github_prs)
),
deleted_pending_github_suites AS (
    DELETE FROM github_pending_check_suite WHERE workspace_id = $1
),
deleted_channel_task_deliveries AS (
    DELETE FROM channel_task_delivery
    WHERE installation_id IN (SELECT id FROM ws_channel_installations)
),
deleted_channel_outbound_messages AS (
    DELETE FROM channel_outbound_message
    WHERE installation_id IN (SELECT id FROM ws_channel_installations)
),
deleted_channel_reply_deliveries AS (
    DELETE FROM channel_reply_delivery
    WHERE installation_id IN (SELECT id FROM ws_channel_installations)
),
deleted_channel_chat_contexts AS (
    DELETE FROM channel_chat_context_generation
    WHERE chat_session_id IN (SELECT id FROM ws_sessions)
),
deleted_vcs_commit_statuses AS (
    DELETE FROM vcs_commit_status
    WHERE connection_id IN (SELECT id FROM ws_vcs_connections)
),
deleted_channel_chat_bindings AS (
    DELETE FROM channel_chat_session_binding
    WHERE installation_id IN (SELECT id FROM ws_channel_installations)
       OR chat_session_id IN (SELECT id FROM ws_sessions)
),
deleted_dingtalk_group_routes AS (
    DELETE FROM dingtalk_group_route WHERE workspace_id = $1
),
deleted_channel_inbound_dedup AS (
    DELETE FROM channel_inbound_message_dedup
    WHERE installation_id IN (SELECT id FROM ws_channel_installations)
),
deleted_channel_inbound_audit AS (
    DELETE FROM channel_inbound_audit
    WHERE installation_id IN (SELECT id FROM ws_channel_installations)
),
deleted_channel_user_bindings AS (
    DELETE FROM channel_user_binding WHERE workspace_id = $1
),
deleted_channel_binding_tokens AS (
    DELETE FROM channel_binding_token WHERE workspace_id = $1
),
deleted_wecom_install_sessions AS (
    DELETE FROM wecom_install_session WHERE workspace_id = $1
),
deleted_weixin_login_sessions AS (
    DELETE FROM weixin_login_session WHERE workspace_id = $1
),
deleted_weixin_account_states AS (
    DELETE FROM weixin_account_state
    WHERE installation_id IN (SELECT id FROM ws_channel_installations)
),
deleted_workspace_composio_connections AS (
    DELETE FROM workspace_composio_connection WHERE workspace_id = $1
),
deleted_remote_app_connections AS (
    DELETE FROM remote_app_connection
    WHERE (scope = 'team' AND owner_id = $1) OR workspace_id = $1
),
deleted_lark_app_connections AS (
    DELETE FROM lark_app_connection
    WHERE (scope = 'team' AND owner_id = $1) OR workspace_id = $1
),
deleted_personal_composio_connections AS (
    DELETE FROM user_composio_connection WHERE workspace_id = $1
),
deleted_agent_apps AS (
    DELETE FROM agent_app WHERE workspace_id = $1
),
deleted_app_action_rules AS (
    DELETE FROM app_action_rule WHERE workspace_id = $1
),
deleted_app_action_requests AS (
    DELETE FROM app_action_request WHERE workspace_id = $1
),
deleted_app_tool_calls AS (
    DELETE FROM app_tool_call WHERE workspace_id = $1
),
deleted_issue_environments AS (
    DELETE FROM issue_environment WHERE workspace_id = $1
),
deleted_issue_environment_commands AS (
    DELETE FROM issue_environment_command WHERE workspace_id = $1
),
deleted_issue_environment_configs AS (
    DELETE FROM issue_environment_config WHERE workspace_id = $1
),
deleted_workspace_app_settings AS (
    DELETE FROM workspace_app_setting WHERE workspace_id = $1
),
deleted_app_tool_class_overrides AS (
    DELETE FROM app_tool_class_override WHERE workspace_id = $1
),
deleted_lark_chat_bindings AS (
    DELETE FROM lark_chat_session_binding
    WHERE installation_id IN (SELECT id FROM ws_lark_installations)
       OR chat_session_id IN (SELECT id FROM ws_sessions)
),
deleted_lark_inbound_dedup AS (
    DELETE FROM lark_inbound_message_dedup
    WHERE installation_id IN (SELECT id FROM ws_lark_installations)
),
deleted_lark_inbound_audit AS (
    DELETE FROM lark_inbound_audit
    WHERE installation_id IN (SELECT id FROM ws_lark_installations)
),
deleted_lark_user_bindings AS (
    DELETE FROM lark_user_binding WHERE workspace_id = $1
),
deleted_lark_binding_tokens AS (
    DELETE FROM lark_binding_token WHERE workspace_id = $1
)
-- Keep the two-system cleanup ledger until object storage has been settled.
-- Moving every row out of pending also prevents a concurrent media bind from
-- attaching an object after the workspace teardown commits. The reconciler
-- performs the idempotent object delete and clears the row afterwards.
UPDATE channel_media_pending_object
SET state = CASE
        WHEN state = 'tombstoned' THEN 'tombstoned'
        ELSE 'deleting'
    END,
    lease_token = NULL,
    lease_expires_at = NULL,
    next_attempt_at = now(),
    last_error = NULL
WHERE channel_media_pending_object.workspace_id = $1;

-- name: DeleteWorkspaceChatMessages :exec
DELETE FROM chat_message
WHERE chat_session_id IN (
    SELECT id FROM chat_session WHERE chat_session.workspace_id = $1
);

-- name: DeleteWorkspaceCommunicationRoots :exec
WITH
-- No foreign keys on the attention tables. Items carry workspace_id; marks have none, so
-- their chain root is one of this workspace's sessions.
deleted_attention_items AS (
    DELETE FROM chat_attention_item WHERE workspace_id = $1
),
deleted_attention_marks AS (
    DELETE FROM chat_attention_mark
    WHERE chain_root_session_id IN (
        SELECT id FROM chat_session WHERE chat_session.workspace_id = $1
    )
),
deleted_turn_outcomes AS (
    DELETE FROM chat_turn_outcome WHERE workspace_id = $1
),
deleted_sessions AS (
    DELETE FROM chat_session WHERE chat_session.workspace_id = $1
),
deleted_dingtalk_group_presence AS (
    DELETE FROM dingtalk_group_presence WHERE workspace_id = $1
),
deleted_dingtalk_bot_identity AS (
    DELETE FROM dingtalk_bot_identity WHERE workspace_id = $1
),
deleted_channel_installations AS (
    DELETE FROM channel_installation
    WHERE channel_installation.workspace_id = $1
)
DELETE FROM lark_installation WHERE lark_installation.workspace_id = $1;

-- name: LockIssuesOfWorkspaceCommentTasks :exec
-- Runs before DeleteWorkspaceComments. A run can name one of the workspace's
-- comments from an issue of a neighbour workspace, and nulling that trigger
-- locks the run's issue. Take those issues first, in ascending id order.
SELECT 1 FROM issue i
WHERE i.id IN (
    SELECT t.issue_id FROM agent_task_queue t
    JOIN comment c ON c.id = t.trigger_comment_id
    WHERE c.workspace_id = @workspace_id AND t.issue_id IS NOT NULL
)
ORDER BY i.id
FOR NO KEY UPDATE OF i;

-- name: DeleteWorkspaceComments :exec
DELETE FROM comment WHERE comment.workspace_id = $1;

-- name: DeleteWorkspaceIssueRoots :exec
WITH deleted_wakeup_pr_events AS (
 DELETE FROM issue_wakeup_pr_event WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE workspace_id=$1)
), deleted_ci_advances AS (
 DELETE FROM issue_ci_advance WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)
), deleted_workflow_switch_pending AS (
 DELETE FROM issue_workflow_switch_pending WHERE workspace_id=$1
), deleted_wakeup_receipts AS (
 DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE workspace_id=$1)
), deleted_wakeups AS (
 DELETE FROM issue_wakeup WHERE workspace_id=$1
), deleted_wakeup_definitions AS (
 DELETE FROM issue_wakeup_definition WHERE workspace_id=$1
), deleted_dm_progress_follows AS (
 DELETE FROM dm_progress_follow WHERE workspace_id=$1
), deleted_dm_progress_lanes AS (
 DELETE FROM dm_progress_lane WHERE workspace_id=$1
), deleted_dm_progress_data_incidents AS (
 DELETE FROM dm_progress_data_incident WHERE workspace_id=$1
), deleted_wakeup_aggregate_reservations AS (
 DELETE FROM wakeup_aggregate_reservation WHERE workspace_id=$1
), deleted_wakeup_aggregate_budgets AS (
 DELETE FROM wakeup_aggregate_budget WHERE workspace_id=$1
), deleted_wakeup_scoped_events AS (
 DELETE FROM wakeup_scoped_event WHERE workspace_id=$1
),
deleted_child_events AS (
 DELETE FROM issue_child_event WHERE workspace_id=$1
),
deleted_unread AS (
 DELETE FROM issue_unread WHERE workspace_id=$1
),
deleted_notify_cursors AS (
 DELETE FROM issue_notify_cursor WHERE workspace_id=$1
),
deleted_description_collab_state AS (
 DELETE FROM issue_description_collab_state WHERE workspace_id=$1
),
deleted_description_revisions AS (
 DELETE FROM issue_description_collab_revision WHERE workspace_id=$1
),
deleted_issues AS (
    DELETE FROM issue WHERE issue.workspace_id = $1
),
deleted_labels AS (
    DELETE FROM issue_label WHERE issue_label.workspace_id = $1
),
deleted_properties AS (
    DELETE FROM issue_property WHERE issue_property.workspace_id = $1
),
deleted_issue_views AS (
    DELETE FROM issue_view WHERE issue_view.workspace_id = $1
),
deleted_issue_view_preferences AS (
    DELETE FROM issue_view_preference
    WHERE issue_view_preference.workspace_id = $1
),
-- CHE-9190: members' offline-banner dismissals carry no FK.
deleted_machine_banner_dismissals AS (
    DELETE FROM machine_banner_dismissal
    WHERE machine_banner_dismissal.workspace_id = $1
)
DELETE FROM quick_action WHERE quick_action.workspace_id = $1;

-- name: DeleteWorkspaceAutopilotRuns :exec
DELETE FROM autopilot_run
WHERE autopilot_id IN (
    SELECT id FROM autopilot WHERE autopilot.workspace_id = $1
);

-- name: DeleteWorkspaceAutopilotQuotaReservations :exec
DELETE FROM autopilot_quota_reservation
WHERE autopilot_quota_reservation.workspace_id = $1;

-- name: DeleteWorkspaceAutopilotQuotaPeriods :exec
DELETE FROM autopilot_quota_period
WHERE autopilot_quota_period.workspace_id = $1;

-- name: DeleteWorkspaceAppToolCallQuotaPeriods :exec
DELETE FROM app_tool_call_quota_period
WHERE app_tool_call_quota_period.workspace_id = $1;

-- name: DeleteWorkspaceEntitlementLimitOverages :exec
DELETE FROM entitlement_limit_overage
WHERE entitlement_limit_overage.workspace_id = $1;

-- name: DeleteWorkspaceEntitlementFeatureAttempts :exec
DELETE FROM entitlement_feature_attempt
WHERE entitlement_feature_attempt.workspace_id = $1;

-- name: DeleteWorkspaceDashboardRangeViews :exec
DELETE FROM dashboard_range_view
WHERE dashboard_range_view.workspace_id = $1;

-- name: DeleteWorkspaceAutopilotChildren :exec
WITH
deleted_triggers AS (
    DELETE FROM autopilot_trigger
    WHERE autopilot_id IN (
        SELECT id FROM autopilot WHERE autopilot.workspace_id = $1
    )
)
DELETE FROM autopilot_rule_version
WHERE autopilot_rule_version.workspace_id = $1;

-- name: DeleteWorkspaceAutopilots :exec
DELETE FROM autopilot WHERE autopilot.workspace_id = $1;

-- name: DeleteWorkspacePullRequests :exec
WITH deleted_github_webhook_dispatches AS (
    DELETE FROM github_webhook_dispatch
    WHERE github_webhook_dispatch.workspace_id = $1
), deleted_github_snapshot_approvals AS (
    DELETE FROM github_snapshot_approval
    WHERE github_snapshot_approval.workspace_id = $1
), deleted_github_webhook_revisions AS (
    DELETE FROM github_webhook_revision
    WHERE github_webhook_revision.workspace_id = $1
), deleted_issue_pr_events AS (
    -- Runs after DeleteWorkspaceIssueRoots: a capture that share-locked an issue
    -- has committed by then, so this sweep sees its events (CHE-2298 a1).
    DELETE FROM issue_pr_event WHERE issue_pr_event.workspace_id = $1
), deleted_github_prs AS (
    DELETE FROM github_pull_request
    WHERE github_pull_request.workspace_id = $1
)
DELETE FROM vcs_pull_request WHERE vcs_pull_request.workspace_id = $1;

-- name: DeleteWorkspaceConnections :exec
WITH deleted_github_installations AS (
    DELETE FROM github_installation
    WHERE github_installation.workspace_id = $1
)
DELETE FROM vcs_connection WHERE vcs_connection.workspace_id = $1;

-- name: DeleteWorkspaceSquadsAndSkills :exec
WITH deleted_squads AS (
    DELETE FROM squad WHERE squad.workspace_id = $1
),
deleted_skill_versions AS (
    -- Keyed by skill_id so the delete uses idx_skill_version_skill_version.
    DELETE FROM skill_version
    WHERE skill_version.skill_id IN (SELECT skill.id FROM skill WHERE skill.workspace_id = $1)
)
DELETE FROM skill WHERE skill.workspace_id = $1;

-- name: DeleteWorkspacePluginData :exec
-- Plugin relationships have no foreign keys or cascades. Storage and secrets
-- hang off the installation, so both leaf tables are cleared through the
-- workspace's installation ids before the installations themselves.
WITH installations AS MATERIALIZED (
    SELECT plugin_installation.id
    FROM plugin_installation
    WHERE plugin_installation.workspace_id = $1
),
deleted_storage AS (
    DELETE FROM plugin_storage
    WHERE installation_id IN (SELECT id FROM installations)
),
deleted_secrets AS (
    DELETE FROM plugin_secret
    WHERE installation_id IN (SELECT id FROM installations)
),
deleted_hook_schedules AS (
    DELETE FROM plugin_hook_schedule
    WHERE installation_id IN (SELECT id FROM installations)
),
deleted_guard_metadata_keys AS (
    DELETE FROM plugin_guard_metadata_key
    WHERE installation_id IN (SELECT id FROM installations)
),
-- Hook call records are workspace-scoped in their own right, so this deletes by
-- workspace rather than through the installation ids: a row whose installation
-- was already uninstalled would otherwise survive the workspace it described.
deleted_invocations AS (
    DELETE FROM plugin_invocation
    WHERE workspace_id = $1
),
-- Published artifacts are workspace-scoped too, and independent of whether
-- anything installed them. Deleting the workspace without these would leave the
-- stored bundles as the largest orphan the plugin surface can produce.
versions AS MATERIALIZED (
    SELECT plugin_package_version.id
    FROM plugin_package_version
    WHERE plugin_package_version.workspace_id = $1
),
deleted_package_files AS (
    DELETE FROM plugin_package_file
    WHERE version_id IN (SELECT id FROM versions)
),
deleted_package_versions AS (
    DELETE FROM plugin_package_version
    WHERE workspace_id = $1
),
deleted_packages AS (
    DELETE FROM plugin_package
    WHERE workspace_id = $1
)
DELETE FROM plugin_installation WHERE id IN (SELECT id FROM installations);

-- name: DeleteWorkspaceAgents :exec
DELETE FROM agent WHERE agent.workspace_id = $1;

-- name: DeleteWorkspaceRuntimesAndProjects :exec
WITH
deleted_runtimes AS (
    DELETE FROM agent_runtime WHERE agent_runtime.workspace_id = $1
),
deleted_runtime_rate_limits AS (
    DELETE FROM runtime_rate_limit WHERE runtime_rate_limit.workspace_id = $1
),
deleted_profiles AS (
    DELETE FROM runtime_profile WHERE runtime_profile.workspace_id = $1
),
deleted_project_members AS (
    DELETE FROM project_member WHERE project_member.workspace_id = $1
),
deleted_project_subscribers AS (
    DELETE FROM project_subscriber WHERE project_subscriber.workspace_id = $1
),
deleted_project_folders AS (
    DELETE FROM project_folder WHERE project_folder.workspace_id = $1
)
DELETE FROM project WHERE project.workspace_id = $1;

-- name: DeleteWorkspaceAdministration :exec
WITH
deleted_members AS (
    DELETE FROM member WHERE member.workspace_id = $1
),
deleted_notification_preferences AS (
    DELETE FROM notification_preference
    WHERE notification_preference.workspace_id = $1
),
deleted_notification_channel_preferences AS (
    DELETE FROM notification_channel_preference
    WHERE notification_channel_preference.workspace_id = $1
),
deleted_pins AS (
    DELETE FROM pinned_item WHERE pinned_item.workspace_id = $1
),
deleted_daemon_tokens AS (
    DELETE FROM daemon_token WHERE daemon_token.workspace_id = $1
),
detached_feedback AS (
    UPDATE feedback
    SET workspace_id = NULL
    WHERE feedback.workspace_id = $1
),
detached_client_usage AS (
    UPDATE client_usage_daily
    SET workspace_id = NULL
    WHERE client_usage_daily.workspace_id = $1
),
deleted_share_links AS (
    DELETE FROM workspace_share_link
    WHERE workspace_share_link.workspace_id = $1
),
-- CHE-4731 browser lease storage: workspace-owned leaves, no FK (migration 99960).
deleted_browser_leases AS (
    DELETE FROM browser_lease WHERE workspace_id = $1
),
deleted_browser_instances AS (
    DELETE FROM browser_instance WHERE workspace_id = $1
),
deleted_browser_profiles AS (
    DELETE FROM browser_profile WHERE workspace_id = $1
),
-- CHE-4737 browser permission grants: workspace-owned leaves, no FK (migration 99964c).
deleted_browser_profile_members AS (
    DELETE FROM browser_profile_member WHERE workspace_id = $1
),
deleted_browser_profile_agents AS (
    DELETE FROM browser_profile_agent WHERE workspace_id = $1
),
-- CHE-7408 merge-queue storage: workspace-owned leaves, no FK (migration 999q).
deleted_merge_queue_intake AS (
    DELETE FROM merge_queue_intake WHERE workspace_id = $1
),
deleted_merge_queue_epoch AS (
    DELETE FROM merge_queue_epoch WHERE workspace_id = $1
),
deleted_merge_queue_association AS (
    DELETE FROM merge_queue_association WHERE workspace_id = $1
),
deleted_merge_queue_wait AS (
    DELETE FROM merge_queue_wait WHERE workspace_id = $1
),
deleted_merge_queue_pr_close AS (
    DELETE FROM merge_queue_pr_close WHERE workspace_id = $1
),
deleted_merge_queue_enqueue_event AS (
    DELETE FROM merge_queue_enqueue_event WHERE workspace_id = $1
),
deleted_merge_queue_state AS (
    DELETE FROM merge_queue_state WHERE workspace_id = $1
),
deleted_merge_queue_evidence AS (
    DELETE FROM merge_queue_evidence WHERE workspace_id = $1
),
-- CHE-7545 workspace-owned leaves with workspace_id and no FK.
deleted_ask_recovery_notice AS (
    DELETE FROM ask_recovery_notice WHERE workspace_id = $1
),
deleted_ask_repair_root AS (
    DELETE FROM ask_repair_root WHERE workspace_id = $1
),
deleted_browser_gateway_credential AS (
    DELETE FROM browser_gateway_credential WHERE workspace_id = $1
),
deleted_issue_handoff_dispatch AS (
    DELETE FROM issue_handoff_dispatch WHERE workspace_id = $1
),
deleted_issue_handoff_operation AS (
    DELETE FROM issue_handoff_operation WHERE workspace_id = $1
),
deleted_issue_step_assignee AS (
    DELETE FROM issue_step_assignee WHERE workspace_id = $1
),
deleted_issue_step_watchdog_action AS (
    DELETE FROM issue_step_watchdog_action WHERE workspace_id = $1
),
deleted_merge_receipt_fact AS (
    DELETE FROM merge_receipt_fact WHERE workspace_id = $1
),
deleted_merge_veto AS (
    DELETE FROM merge_veto WHERE workspace_id = $1
),
deleted_merge_veto_deadline AS (
    DELETE FROM merge_veto_deadline WHERE workspace_id = $1
),
deleted_weekly_run_guard_allowance AS (
    DELETE FROM weekly_run_guard_allowance WHERE workspace_id = $1
),
deleted_weekly_run_guard_refusal AS (
    DELETE FROM weekly_run_guard_refusal WHERE workspace_id = $1
),
deleted_decision_backing_lane AS (
    DELETE FROM decision_backing_lane WHERE workspace_id = $1
),
deleted_guard_decision AS (
    DELETE FROM guard_decision WHERE workspace_id = $1
)
DELETE FROM workspace_invitation
WHERE workspace_invitation.workspace_id = $1;

-- name: DeleteWorkspacePersonalAccessTokens :many
-- Delete PATs pinned to the deleted workspace (leaving global PATs with
-- workspace_id IS NULL untouched) and return their hashes for cache eviction.
DELETE FROM personal_access_token
WHERE workspace_id = $1
RETURNING token_hash;

-- name: DeleteWorkspaceMCPOAuthData :exec
-- Delete workspace-bound MCP OAuth auth codes, tokens, and grants.
WITH
    deleted_codes AS (
        DELETE FROM mcp_oauth_auth_code
        WHERE mcp_oauth_auth_code.workspace_id = $1
    ),
    deleted_tokens AS (
        DELETE FROM mcp_oauth_token
        WHERE mcp_oauth_token.workspace_id = $1
    )
DELETE FROM mcp_oauth_grant
WHERE mcp_oauth_grant.workspace_id = $1;

-- name: DeleteWorkspaceMCPCallLogs :exec
DELETE FROM mcp_call_log
WHERE workspace_id = $1;
