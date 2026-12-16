-- name: ListWorkspaces :many
-- The role narrows what a guest is shown (workspaceResponseFor). A role this
-- build does not know is no membership (see GetMemberByUserAndWorkspace).
SELECT w.id, w.name, w.slug, w.description, w.settings,
       w.created_at, w.updated_at, w.context, w.repos,
       w.issue_prefix, w.issue_counter, w.avatar_url, w.attribution_fail_closed,
       w.export_redaction_mode, w.export_manifest_retention_days,
       w.decision_passkey_gate, w.policy_revision,
       w.scheduling_paused_at, w.scheduling_paused_by, m.pinned_at,
       m.role
FROM member m
JOIN workspace w ON w.id = m.workspace_id
WHERE m.user_id = $1
  AND m.role IN ('owner', 'admin', 'member', 'guest')
ORDER BY m.pinned_at DESC NULLS LAST, w.created_at ASC;

-- name: ListDaemonWorkspaces :many
-- Daemons only need the membership set and display name to discover which
-- workspaces should have local runtimes. Keep this projection intentionally
-- narrow so the periodic consistency check never reads UI-only JSON/text
-- columns such as settings, repos, or context. A role this build does not
-- know is no membership (see GetMemberByUserAndWorkspace).
--
-- updated_at and runtime_profiles_version let a reconnecting daemon skip
-- re-reading repos/settings and runtime profiles that have not changed
-- (MUL-11124). Every write to settings or repos bumps updated_at, and every
-- runtime profile write bumps its own updated_at. An empty profile set still
-- has a version (the md5 of '').
SELECT w.id, w.name, w.updated_at,
       COALESCE((
           SELECT md5(COALESCE(string_agg(p.id::text || '@' || extract(epoch FROM p.updated_at)::text, ',' ORDER BY p.id), ''))
           FROM runtime_profile p
           WHERE p.workspace_id = w.id
       ), '')::text AS runtime_profiles_version
FROM member m
JOIN workspace w ON w.id = m.workspace_id
WHERE m.user_id = $1
  AND m.role IN ('owner', 'admin', 'member', 'guest')
ORDER BY w.id ASC;

-- name: GetDaemonWorkspace :one
-- Workspace-scoped daemon tokens do not carry a user ID. This narrow lookup
-- lets them use the same endpoint without widening their token scope. Returns
-- the same versions as ListDaemonWorkspaces.
SELECT w.id, w.name, w.updated_at,
       COALESCE((
           SELECT md5(COALESCE(string_agg(p.id::text || '@' || extract(epoch FROM p.updated_at)::text, ',' ORDER BY p.id), ''))
           FROM runtime_profile p
           WHERE p.workspace_id = w.id
       ), '')::text AS runtime_profiles_version
FROM workspace w
WHERE w.id = $1;

-- name: GetWorkspace :one
SELECT * FROM workspace
WHERE id = $1;

-- name: GetWorkspaceForUpdate :one
-- Scheduling pause/resume reads the prior state under this lock, so the caller
-- that flips it is the only one that sees a transition.
SELECT * FROM workspace
WHERE id = $1
FOR UPDATE;

-- name: GetWorkspaceBySlug :one
SELECT * FROM workspace
WHERE slug = $1;

-- name: GetWorkspaceAttributionFailClosed :one
-- Lean read of the fail-closed attribution policy for the enqueue hot path
-- (MUL-4302 §3.5), avoiding a full workspace-row fetch.
SELECT attribution_fail_closed FROM workspace
WHERE id = $1;

-- name: GetWorkspaceExportPrivacy :one
-- CHE-766: lean read of the export privacy policy for the CHE-755 export
-- handler's fail-closed mode check, avoiding a full workspace-row fetch.
SELECT export_redaction_mode, export_manifest_retention_days FROM workspace
WHERE id = $1;

-- name: GetWorkspaceExportPrivacyForUpdate :one
-- CHE-766: same lean projection as GetWorkspaceExportPrivacy, but FOR UPDATE
-- so UpdateWorkspaceExportPrivacy's read-modify-write is atomic against a
-- second concurrent PATCH: two admins racing a partial update (one setting
-- only redaction_mode, the other only manifest_retention_days) cannot each
-- read the pre-update row and clobber the other's field. Call inside the same
-- transaction as the subsequent UpdateWorkspaceExportPrivacy.
SELECT export_redaction_mode, export_manifest_retention_days FROM workspace
WHERE id = $1
FOR UPDATE;

-- name: UpdateWorkspaceExportPrivacy :one
-- CHE-766: dedicated, validated write path for the export privacy policy.
-- Deliberately separate from UpdateWorkspace's generic settings blob: mode
-- and retention_days are security-relevant and must go through the
-- handler's own CHECK-backed validation and owner/admin ACL, never through
-- an unvalidated settings overwrite.
UPDATE workspace SET
    export_redaction_mode = $2,
    export_manifest_retention_days = $3,
    updated_at = now()
WHERE id = $1
RETURNING export_redaction_mode, export_manifest_retention_days;

-- name: CreateWorkspace :one
INSERT INTO workspace (name, slug, description, context, issue_prefix)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: UpdateWorkspace :one
UPDATE workspace SET
    name = COALESCE(sqlc.narg('name'), name),
    description = COALESCE(sqlc.narg('description'), description),
    context = COALESCE(sqlc.narg('context'), context),
    -- CHE-1612: compact_prompt patches one settings key; every other key survives.
    -- CHE-1806: auto_compact patches one settings key the same way, merging the
    -- named fields into the saved object so an unnamed field keeps its value.
    -- CHE-2269: github_review_members / github_review_authors replace one settings
    -- key each; the other survives.
    -- CHE-3296: idle_started_guard merges named fields into the saved object, so
    -- the statuses list and any unnamed field keep their value.
    -- CHE-11666: step_watchdog merges named fields into the saved object.
    -- CHE-3706: harness_profile sets or (reset) removes one settings key.
    -- CHE-6969: auto_close replaces its one settings key.
    -- CHE-6973: blocked_run_skip replaces its one settings key.
    -- CHE-6460: decision_ask_park replaces its one settings key.
    -- CHE-9026: run_guard and run_budget each replace their one settings key.
    -- CHE-6992: wakeup_live_join replaces its one settings key.
    -- CHE-7408: merge_queue is an object holding only the merge-queue keys the
    -- handler validated; it replaces those keys and leaves every other key.
    -- CHE-10671: commit_author_app sets settings.commit_author_app alone.
    -- CHE-11904: load_smoothing_ceiling_enabled sets settings.load_smoothing_ceiling_enabled alone.
    -- CHE-12196: liveness_reconciler merges named fields (mode, orphan_minutes) into the saved object.
    -- CHE-13096: wip_cap and wip_decay merge named fields into their saved object,
    -- so an unnamed field and every other settings key keep the value stored now.
    settings = (
        SELECT CASE
            WHEN sqlc.narg('wip_decay')::jsonb IS NOT NULL THEN jsonb_set(wd.v, '{wip_decay}', (CASE WHEN jsonb_typeof(wd.v -> 'wip_decay') = 'object' THEN wd.v -> 'wip_decay' ELSE '{}'::jsonb END) || sqlc.narg('wip_decay')::jsonb)
            ELSE wd.v
        END
        FROM (SELECT CASE
            WHEN sqlc.narg('wip_cap')::jsonb IS NOT NULL THEN jsonb_set(wc.v, '{wip_cap}', (CASE WHEN jsonb_typeof(wc.v -> 'wip_cap') = 'object' THEN wc.v -> 'wip_cap' ELSE '{}'::jsonb END) || sqlc.narg('wip_cap')::jsonb)
            ELSE wc.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('liveness_reconciler')::jsonb IS NOT NULL THEN jsonb_set(lr.v, '{liveness_reconciler}', (CASE WHEN jsonb_typeof(lr.v -> 'liveness_reconciler') = 'object' THEN lr.v -> 'liveness_reconciler' ELSE '{}'::jsonb END) || sqlc.narg('liveness_reconciler')::jsonb)
            ELSE lr.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('load_smoothing_ceiling_enabled')::jsonb IS NOT NULL THEN jsonb_set(ls.v, '{load_smoothing_ceiling_enabled}', sqlc.narg('load_smoothing_ceiling_enabled')::jsonb)
            ELSE ls.v
        END
        FROM (SELECT CASE
            WHEN sqlc.narg('commit_author_app')::jsonb IS NOT NULL THEN jsonb_set(q.v, '{commit_author_app}', sqlc.narg('commit_author_app')::jsonb)
            ELSE q.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('merge_queue')::jsonb IS NOT NULL THEN w.v || sqlc.narg('merge_queue')::jsonb
            ELSE w.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('harness_profile_reset')::bool THEN h.v - 'harness_profile'
            WHEN sqlc.narg('harness_profile')::text IS NOT NULL THEN jsonb_set(h.v, '{harness_profile}', to_jsonb(sqlc.narg('harness_profile')::text))
            ELSE h.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('ask_guard_mode')::jsonb IS NOT NULL THEN jsonb_set(d.v, '{ask_guard_mode}', sqlc.narg('ask_guard_mode')::jsonb)
            ELSE d.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('run_guard')::jsonb IS NOT NULL THEN jsonb_set(x.v, '{run_guard}', sqlc.narg('run_guard')::jsonb)
            ELSE x.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('run_budget')::jsonb IS NOT NULL THEN jsonb_set(y.v, '{run_budget}', sqlc.narg('run_budget')::jsonb)
            ELSE y.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('wakeup_live_join')::jsonb IS NOT NULL THEN jsonb_set(l.v, '{wakeup_live_join}', sqlc.narg('wakeup_live_join')::jsonb)
            ELSE l.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('decision_ask_park')::jsonb IS NOT NULL THEN jsonb_set(k.v, '{decision_ask_park}', sqlc.narg('decision_ask_park')::jsonb)
            ELSE k.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('blocked_run_skip')::jsonb IS NOT NULL THEN jsonb_set(b.v, '{blocked_run_skip}', sqlc.narg('blocked_run_skip')::jsonb)
            ELSE b.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('auto_close')::jsonb IS NOT NULL THEN jsonb_set(c.v, '{auto_close}', sqlc.narg('auto_close')::jsonb)
            ELSE c.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('time_wakeup_skip')::jsonb IS NOT NULL THEN jsonb_set(t.v, '{time_wakeup_skip}', sqlc.narg('time_wakeup_skip')::jsonb)
            ELSE t.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('step_watchdog')::jsonb IS NOT NULL THEN jsonb_set(sw.v, '{step_watchdog}', (CASE WHEN jsonb_typeof(sw.v -> 'step_watchdog') = 'object' THEN sw.v -> 'step_watchdog' ELSE '{}'::jsonb END) || sqlc.narg('step_watchdog')::jsonb)
            ELSE sw.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('idle_started_guard')::jsonb IS NOT NULL THEN jsonb_set(g.v, '{idle_started_guard}', COALESCE(g.v -> 'idle_started_guard', '{}'::jsonb) || sqlc.narg('idle_started_guard')::jsonb)
            ELSE g.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('github_review_authors')::jsonb IS NOT NULL THEN jsonb_set(m.v, '{github_review_authors}', sqlc.narg('github_review_authors')::jsonb)
            ELSE m.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('github_review_members')::jsonb IS NOT NULL THEN jsonb_set(a.v, '{github_review_members}', sqlc.narg('github_review_members')::jsonb)
            ELSE a.v
        END AS v FROM (SELECT CASE
            WHEN sqlc.narg('auto_compact_reset')::bool THEN base.v - 'auto_compact'
            WHEN sqlc.narg('auto_compact')::jsonb IS NOT NULL THEN jsonb_set(base.v, '{auto_compact}', COALESCE(base.v -> 'auto_compact', '{}'::jsonb) || sqlc.narg('auto_compact')::jsonb)
            ELSE base.v
        END AS v
        FROM (SELECT CASE
            WHEN sqlc.narg('compact_prompt_reset')::bool THEN COALESCE(sqlc.narg('settings')::jsonb, settings) - 'compact_prompt'
            WHEN sqlc.narg('compact_prompt')::text IS NOT NULL THEN jsonb_set(COALESCE(sqlc.narg('settings')::jsonb, settings), '{compact_prompt}', to_jsonb(sqlc.narg('compact_prompt')::text))
            ELSE COALESCE(sqlc.narg('settings')::jsonb, settings)
        END AS v) AS base OFFSET 0) AS a) AS m) AS g OFFSET 0) AS sw OFFSET 0) AS t) AS c) AS b OFFSET 0) AS k) AS l) AS y) AS x OFFSET 0) AS d) AS h) AS w) AS q) AS ls) AS lr) AS wc) AS wd
    ),
    repos = COALESCE(sqlc.narg('repos'), repos),
    issue_prefix = COALESCE(sqlc.narg('issue_prefix'), issue_prefix),
    avatar_url = COALESCE(sqlc.narg('avatar_url'), avatar_url),
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: LockWorkspaceSettings :one
-- CHE-1727: a settings write reads, reconciles and writes the blob under this
-- lock, so a concurrent pause flip cannot be overwritten by a stale save.
SELECT settings FROM workspace
WHERE id = $1
FOR UPDATE;

-- name: IncrementIssueCounter :one
UPDATE workspace SET issue_counter = issue_counter + 1
WHERE id = $1
RETURNING issue_counter;

-- name: HealIssueCounter :one
-- Operator-shaped repair for a workspace whose issue_counter sits below
-- MAX(issue.number): something persisted a numbered issue row without this
-- counter ever being advanced for it. Deliberately a separate statement from
-- IncrementIssueCounter so a healthy create pays nothing for it, and scoped to
-- one workspace.
--
-- The WHERE guard is what makes a retry meaningful: no row is updated, and sqlc
-- returns no row, unless the counter really is behind — so a collision caused by
-- anything else is never retried against the same taken number. It returns the
-- value it wrote, the value it replaced and the highest number the workspace
-- holds, so a repair can be logged with its before and after instead of leaving
-- no trace for whoever debugs the next occurrence.
WITH target AS (
    SELECT w.id, w.issue_counter,
           (SELECT COALESCE(MAX(i.number), 0)::int FROM issue i WHERE i.workspace_id = w.id) AS max_number
    FROM workspace w
    WHERE w.id = $1
)
UPDATE workspace w SET issue_counter = t.max_number
FROM target t
WHERE w.id = t.id AND w.issue_counter < t.max_number
RETURNING w.issue_counter AS issue_counter,
          t.issue_counter AS previous_counter,
          t.max_number AS max_number;

-- name: LockWorkspaceForDelete :one
-- Taken first by DeleteWorkspace, before it enumerates the workspace's chat
-- sessions. LockChatSessionsByWorkspace only covers sessions that exist when it
-- runs; a CreateChatSession committing during the delete window would add one
-- the lock set never saw, and a finalizer could then insert a restore for it
-- after the sweep's snapshot — orphaning the prompt (#5219).
--
-- The delete window is held closed against new sessions by an EXPLICIT protocol,
-- not the chat_session.workspace_id FK: every session creator takes
-- LockWorkspaceForChatSessionCreate (FOR KEY SHARE) on this row first, and this
-- FOR UPDATE conflicts with it. Keeping the bar in the app layer means it does
-- not silently break if that FK is ever dropped (the codebase is moving FK
-- relationships into the application layer, MUL-3515). Lock order is
-- workspace -> chat_session -> agent_task_queue; the finalizer never touches
-- workspace, so this cannot deadlock against it.
SELECT id FROM workspace WHERE id = $1 FOR UPDATE;

-- name: LockWorkspaceForChatSessionCreate :one
-- The creator half of the workspace delete/create protocol (#5219). Every
-- production path that inserts a chat_session takes this FOR KEY SHARE lock on the
-- parent workspace row, inside its transaction, before CreateChatSession. It
-- conflicts with DeleteWorkspace's FOR UPDATE (so a create is blocked while a
-- delete is in progress, and vice versa) but not with other creators (FOR KEY
-- SHARE locks share), so concurrent session creation stays unserialized. This
-- makes the mutual exclusion explicit rather than leaning on the workspace FK's
-- implicit FOR KEY SHARE, which would vanish if that FK is dropped.
SELECT id FROM workspace WHERE id = $1 FOR KEY SHARE;

-- name: LockWorkspaceForJevCredentialWrite :one
-- Credential writes and key rotation must take the workspace row lock in their
-- own transaction. It conflicts with DeleteWorkspace's FOR UPDATE lock: a
-- write that wins commits before teardown and is swept, while a write that
-- loses sees no workspace row after teardown commits and fails closed.
SELECT id FROM workspace WHERE id = $1 FOR KEY SHARE;

-- name: DeleteWorkspace :exec
-- The channel_* tables (MUL-3515 §4), resource-label junctions, custom issue
-- property definitions, and quick actions carry NO FK to workspace, so — unlike the CASCADE-backed
-- tables the DELETE below sweeps — they are not cleaned up implicitly. Remove
-- their workspace-owned rows here so they commit or roll back atomically with
-- the workspace row.
WITH ws_installations AS (
    SELECT id FROM channel_installation WHERE workspace_id = $1
),
ws_sessions AS (
    SELECT id FROM chat_session WHERE workspace_id = $1
),
ws_agents AS (
    SELECT id FROM agent WHERE workspace_id = $1
),
ws_skills AS (
    SELECT id FROM skill WHERE workspace_id = $1
),
cleared_agent_label_assignments AS (
    DELETE FROM agent_to_label WHERE agent_id IN (SELECT id FROM ws_agents)
),
cleared_skill_label_assignments AS (
    DELETE FROM skill_to_label WHERE skill_id IN (SELECT id FROM ws_skills)
),
cleared_channel_task_deliveries AS (
    DELETE FROM channel_task_delivery WHERE installation_id IN (SELECT id FROM ws_installations)
),
cleared_channel_outbound_messages AS (
    DELETE FROM channel_outbound_message WHERE installation_id IN (SELECT id FROM ws_installations)
),
cleared_channel_reply_deliveries AS (
    DELETE FROM channel_reply_delivery WHERE installation_id IN (SELECT id FROM ws_installations)
),
cleared_chat_sessions AS (
    DELETE FROM channel_chat_session_binding WHERE installation_id IN (SELECT id FROM ws_installations)
    RETURNING chat_session_id
),
cleared_chat_contexts AS (
    DELETE FROM channel_chat_context_generation
    WHERE chat_session_id IN (SELECT chat_session_id FROM cleared_chat_sessions)
       OR chat_session_id IN (SELECT id FROM ws_sessions)
),
cleared_outbound_cards AS (
    -- channel_outbound_card_message is keyed by chat_session_id (no FK); its own
    -- chat_session rows cascade away with the workspace, so reach the cards through
    -- the just-removed chat-session bindings, which still carry the id.
    DELETE FROM channel_outbound_card_message
    WHERE chat_session_id IN (SELECT chat_session_id FROM cleared_chat_sessions)
),
cleared_chat_submission_receipts AS (
    DELETE FROM chat_submission_receipt WHERE chat_submission_receipt.workspace_id = $1
),
cleared_comment_idempotency_receipts AS (
    DELETE FROM comment_idempotency_receipt WHERE comment_idempotency_receipt.workspace_id = $1
),
cleared_draft_restores AS (
    -- chat_draft_restore is keyed by chat_session_id with no FK (MUL-3515) and has
    -- no reaper, while its chat_session rows cascade away with the workspace. Reach
    -- them directly through chat_session (unlike the cards above, this is not
    -- limited to channel-bound sessions) or every pending restore — each holding a
    -- user's prompt text — would outlive the workspace permanently (#5219).
    --
    -- This sweep only sees restores committed before the statement's snapshot, so
    -- the caller must already hold LockChatSessionsByWorkspace: that lock is what
    -- keeps FinalizeDeferredCancelledChat from inserting one behind it.
    DELETE FROM chat_draft_restore
    WHERE chat_session_id IN (SELECT id FROM chat_session WHERE workspace_id = $1)
),
cleared_inbound_dedup AS (
    DELETE FROM channel_inbound_message_dedup WHERE installation_id IN (SELECT id FROM ws_installations)
),
cleared_dingtalk_group_presence AS (
    DELETE FROM dingtalk_group_presence WHERE installation_id IN (SELECT id FROM ws_installations)
),
cleared_dingtalk_bot_identity AS (
    DELETE FROM dingtalk_bot_identity WHERE installation_id IN (SELECT id FROM ws_installations)
),
cleared_dingtalk_group_routes AS (
    DELETE FROM dingtalk_group_route WHERE workspace_id = $1
),
cleared_audit AS (
    -- Purge, don't detach: the workspace is gone and channel_inbound_audit has no
    -- workspace_id and no reaper, so a detached (NULL) row would be permanently
    -- unattributable. (Reclaim, where the workspace survives, still detaches.)
    DELETE FROM channel_inbound_audit WHERE installation_id IN (SELECT id FROM ws_installations)
),
cleared_user_bindings AS (
    DELETE FROM channel_user_binding WHERE workspace_id = $1
),
cleared_binding_tokens AS (
    DELETE FROM channel_binding_token WHERE workspace_id = $1
),
cleared_installations AS (
    DELETE FROM channel_installation WHERE workspace_id = $1
),
cleared_issue_properties AS (
    DELETE FROM issue_property WHERE workspace_id = $1
),
cleared_quick_actions AS (
    DELETE FROM quick_action WHERE workspace_id = $1
),
cleared_daemon_pauses AS (
    DELETE FROM daemon_pause WHERE workspace_id = $1
),
cleared_ops_snapshots AS (
    DELETE FROM ops_snapshot WHERE workspace_id = $1
),
cleared_ops_snapshots_5m AS (
    DELETE FROM ops_snapshot_5m WHERE workspace_id = $1
),
cleared_agent_task_events AS (
    DELETE FROM agent_task_event WHERE workspace_id = $1
),
ws_mcp_servers AS (
    SELECT id FROM workspace_mcp_server WHERE workspace_id = $1
),
cleared_agent_mcp_bindings AS (
    -- agent_mcp_server carries no FK in either direction, so sweep it from
    -- both sides: the workspace's own servers, and any binding held by an
    -- agent that is about to be removed with the workspace.
    DELETE FROM agent_mcp_server
    WHERE server_id IN (SELECT id FROM ws_mcp_servers)
       OR agent_id IN (SELECT id FROM ws_agents)
),
cleared_workspace_mcp_servers AS (
    DELETE FROM workspace_mcp_server WHERE workspace_id = $1
),
deleted_pending_check_suites AS (
    DELETE FROM github_pending_check_suite WHERE workspace_id = $1
),
ws_github_prs AS (
    SELECT id FROM github_pull_request WHERE workspace_id = $1
),
cleared_github_pr_check_runs AS (
    -- github_pull_request_check_run intentionally has no FK. Remove its rows
    -- before the workspace delete cascades away the parent PR mirrors.
    DELETE FROM github_pull_request_check_run
    WHERE pr_id IN (SELECT id FROM ws_github_prs)
),
-- VCS tables (migration 213) carry no FK to workspace, so they are not cascaded
-- away by the DELETE below. Sweep the workspace's connections, mirrored PRs,
-- their issue links, and CI statuses here. issue_vcs_pull_request has no
-- workspace_id, so reach it through the workspace's PRs; vcs_commit_status has
-- none either, so reach it through the workspace's connections.
ws_vcs_prs AS (
    SELECT id FROM vcs_pull_request WHERE workspace_id = $1
),
ws_vcs_connections AS (
    SELECT id FROM vcs_connection WHERE workspace_id = $1
),
cleared_vcs_pr_links AS (
    DELETE FROM issue_vcs_pull_request
    WHERE pull_request_id IN (SELECT id FROM ws_vcs_prs)
),
cleared_vcs_commit_statuses AS (
    DELETE FROM vcs_commit_status
    WHERE connection_id IN (SELECT id FROM ws_vcs_connections)
),
cleared_vcs_prs AS (
    DELETE FROM vcs_pull_request WHERE workspace_id = $1
),
cleared_vcs_connections AS (
    DELETE FROM vcs_connection WHERE workspace_id = $1
),
cleared_client_usage_workspace AS (
    UPDATE client_usage_daily SET workspace_id = NULL WHERE workspace_id = $1
)
DELETE FROM workspace WHERE workspace.id = $1;

-- name: PauseWorkspaceScheduling :one
-- Pause claim for every agent in the workspace. Same contract as
-- PauseAgentScheduling (idempotent, first actor and time win): enqueue and running tasks are untouched.
UPDATE workspace
SET scheduling_paused_at = COALESCE(scheduling_paused_at, now()),
    scheduling_paused_by = COALESCE(scheduling_paused_by, @actor_id)
WHERE id = @id
RETURNING *;

-- name: ResumeWorkspaceScheduling :one
UPDATE workspace
SET scheduling_paused_at = NULL, scheduling_paused_by = NULL
WHERE id = @id
RETURNING *;

-- name: ListWorkspaceIDsWithLegacyRoutingAgent :many
-- CHE-4116: workspaces still holding the routing setting under its old key.
SELECT id FROM workspace WHERE settings ? 'routing_agent';

-- name: SetWorkspacePinned :one
UPDATE member
SET pinned_at = CASE WHEN @pinned::bool THEN COALESCE(pinned_at, now()) ELSE NULL END
WHERE workspace_id = @workspace_id AND user_id = @user_id
RETURNING pinned_at;
