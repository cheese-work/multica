-- name: CreateIssueWakeup :one
-- workflow_step: see migration 801. A run registering a wakeup decides from the
-- issue's status now, so its wakeup works on that status (CHE-2298).
INSERT INTO issue_wakeup(id,workspace_id,issue_id,agent_id,created_by,source_task_id,parent_comment_id,instruction,kind,mode,event_types,filter_agent_id,filter_task_id,filter_actor_type,filter_actor_id,interval_seconds,cron_expression,timezone,next_fire_at,expires_at,expiry_seconds,on_timeout,condition,max_fires,purpose,decision_request_id,watch_inputs,workflow_step)
VALUES(@id,@workspace_id,@issue_id,@agent_id,@created_by,sqlc.narg(source_task_id),sqlc.narg(parent_comment_id),@instruction,@kind,@mode,@event_types,sqlc.narg(filter_agent_id),sqlc.narg(filter_task_id),sqlc.narg(filter_actor_type),sqlc.narg(filter_actor_id),sqlc.narg(interval_seconds),sqlc.narg(cron_expression),@timezone,sqlc.narg(next_fire_at),sqlc.narg(expires_at),sqlc.narg(expiry_seconds),sqlc.narg(on_timeout),sqlc.narg(condition),sqlc.narg(max_fires),sqlc.narg(purpose),sqlc.narg(decision_request_id),COALESCE(@watch_inputs::text[],'{}'),
 CASE WHEN sqlc.narg(source_task_id)::uuid IS NOT NULL THEN (SELECT i.status FROM issue i WHERE i.id=sqlc.arg(issue_id)::uuid) END) RETURNING *;
-- name: ListIssueWakeups :many
SELECT w.id,w.workspace_id,w.issue_id,w.agent_id,w.created_by,w.source_task_id,w.parent_comment_id,w.instruction,
 w.kind,w.mode,w.event_types,w.filter_actor_type,
 (CASE WHEN actor_agent.id IS NOT NULL OR actor_member.user_id IS NOT NULL THEN w.filter_actor_id END)::uuid AS filter_actor_id,
 COALESCE(actor_agent.name,actor_user.name,'')::text AS filter_actor_name,
 (CASE WHEN source.id IS NOT NULL THEN w.filter_agent_id END)::uuid AS filter_agent_id,
 (CASE WHEN EXISTS(SELECT 1 FROM agent_task_queue ft JOIN agent fa ON fa.id=ft.agent_id AND fa.workspace_id=w.workspace_id
  WHERE ft.id=w.filter_task_id AND ft.issue_id=w.issue_id AND fa.id=ANY(@agent_ids::uuid[])) THEN w.filter_task_id END)::uuid AS filter_task_id,
 w.interval_seconds,w.cron_expression,w.timezone,w.next_fire_at,w.enabled,w.disabled_at,w.revision,
 w.last_task_id,w.last_error,w.created_at,w.updated_at,a.name AS agent_name,source.name AS filter_agent_name,t.status AS last_task_status,
 w.expires_at,w.expiry_seconds,w.on_timeout,w.timed_out_at,
 w.condition,w.max_fires,w.fire_count,w.paused_reason,w.default_rule_key,w.watch_inputs,w.purpose,w.decision_request_id,
 (w.source_task_id IS NOT NULL)::bool AS created_by_agent,creator.name AS created_by_name,
 (CASE WHEN creator_agent.id IS NOT NULL THEN creator_agent.id END)::uuid AS source_agent_id,creator_agent.name AS source_agent_name
FROM issue_wakeup w JOIN agent a ON a.id=w.agent_id AND a.workspace_id=w.workspace_id
LEFT JOIN "user" creator ON creator.id=w.created_by
LEFT JOIN agent_task_queue creator_task ON creator_task.id=w.source_task_id
LEFT JOIN agent creator_agent ON creator_agent.id=creator_task.agent_id AND creator_agent.workspace_id=w.workspace_id AND creator_agent.id=ANY(@agent_ids::uuid[])
LEFT JOIN agent actor_agent ON w.filter_actor_type='agent' AND actor_agent.id=w.filter_actor_id AND actor_agent.workspace_id=w.workspace_id AND actor_agent.id=ANY(@agent_ids::uuid[])
LEFT JOIN member actor_member ON w.filter_actor_type='member' AND actor_member.user_id=w.filter_actor_id AND actor_member.workspace_id=w.workspace_id
LEFT JOIN "user" actor_user ON actor_user.id=actor_member.user_id
LEFT JOIN agent source ON source.id=w.filter_agent_id AND source.workspace_id=w.workspace_id AND source.id=ANY(@agent_ids::uuid[])
LEFT JOIN agent_task_queue t ON t.id=w.last_task_id AND t.issue_id=w.issue_id AND t.agent_id=w.agent_id
WHERE w.workspace_id= @workspace_id AND w.issue_id= @issue_id ORDER BY w.created_at,w.id;

-- name: ListWorkspaceWakeupSummaryRows :many
-- No prompts/history; at most three previews per issue plus exact counts.
WITH ranked AS (
 SELECT w.issue_id,w.id,w.agent_id,a.name AS agent_name,w.kind,w.mode,w.event_types,w.filter_actor_type,
 (CASE WHEN actor_agent.id IS NOT NULL OR actor_member.user_id IS NOT NULL THEN w.filter_actor_id END)::uuid AS filter_actor_id,
 COALESCE(actor_agent.name,actor_user.name,'')::text AS filter_actor_name,
  (CASE WHEN EXISTS(SELECT 1 FROM agent_task_queue ft JOIN agent fa ON fa.id=ft.agent_id AND fa.workspace_id=w.workspace_id
   WHERE ft.id=w.filter_task_id AND ft.issue_id=w.issue_id AND fa.id=ANY(@agent_ids::uuid[])) THEN w.filter_task_id END)::uuid AS filter_task_id,
  source.name AS filter_agent_name,w.interval_seconds,w.cron_expression,w.timezone,w.next_fire_at,w.expires_at,w.condition,
  count(*) OVER(PARTITION BY w.issue_id) AS active_count,
  count(*) FILTER(WHERE w.kind='event') OVER(PARTITION BY w.issue_id) AS event_count,
  row_number() OVER(PARTITION BY w.issue_id ORDER BY w.next_fire_at NULLS LAST,w.created_at,w.id) AS rank
 FROM issue_wakeup w
 JOIN issue i ON i.id=w.issue_id AND i.workspace_id=w.workspace_id
 JOIN agent a ON a.id=w.agent_id AND a.workspace_id=w.workspace_id
 LEFT JOIN agent actor_agent ON w.filter_actor_type='agent' AND actor_agent.id=w.filter_actor_id AND actor_agent.workspace_id=w.workspace_id AND actor_agent.id=ANY(@agent_ids::uuid[])
LEFT JOIN member actor_member ON w.filter_actor_type='member' AND actor_member.user_id=w.filter_actor_id AND actor_member.workspace_id=w.workspace_id
LEFT JOIN "user" actor_user ON actor_user.id=actor_member.user_id
LEFT JOIN agent source ON source.id=w.filter_agent_id AND source.workspace_id=w.workspace_id AND source.id=ANY(@agent_ids::uuid[])
 WHERE w.workspace_id= @workspace_id AND w.enabled
  -- MUL-8472: private projects the caller cannot see.
  AND (sqlc.narg('hidden_project_ids')::uuid[] IS NULL OR NOT (COALESCE(i.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY(sqlc.narg('hidden_project_ids')::uuid[])))
  AND i.status NOT IN ('done','cancelled')
  AND NOT EXISTS(SELECT 1 FROM issue_status s WHERE s.workspace_id=i.workspace_id AND s.key=i.status AND s.category IN ('done','closed'))
  AND NOT EXISTS(SELECT 1 FROM project pp WHERE pp.id=i.project_id AND pp.workspace_id=i.workspace_id AND pp.status IN ('paused','cancelled','completed'))
)
SELECT issue_id,id,agent_id,agent_name,kind,mode,event_types,filter_actor_type,filter_actor_id,filter_actor_name,filter_task_id,filter_agent_name,interval_seconds,cron_expression,timezone,next_fire_at,expires_at,condition,active_count,event_count
FROM ranked WHERE rank<=3 ORDER BY issue_id,rank;
-- name: GetIssueWakeup :one
SELECT * FROM issue_wakeup WHERE id= @id AND workspace_id= @workspace_id;

-- name: HasEnabledActiveWakeupForIssue :one
SELECT EXISTS (
  SELECT 1 FROM issue_wakeup
  WHERE workspace_id = @workspace_id AND issue_id = @issue_id
    AND enabled AND paused_reason IS NULL
);

-- name: LockIssueWakeup :one
SELECT * FROM issue_wakeup WHERE id= @id FOR UPDATE;
-- name: LockWakeupIssue :one
SELECT * FROM issue WHERE id= @id FOR NO KEY UPDATE;
-- name: LockWakeupSourceTask :one
SELECT * FROM agent_task_queue WHERE id= @id AND issue_id= @issue_id FOR UPDATE NOWAIT;
-- name: CancelUnstartedWakeupTasks :many
UPDATE agent_task_queue SET status='cancelled',completed_at=now(),error='Wakeup disabled or updated'
WHERE context->>'wakeup_id'= @wakeup_id::text AND status IN ('queued','deferred') AND started_at IS NULL RETURNING *;
-- name: DisableIssueWakeups :exec
-- Closing wins over every subscription on the issue; reopening does not rearm.
-- A system rule only rests while its issue is closed and resumes on reopen.
-- A waiver follow-up check is meant to run after release, so it outlives the close.
UPDATE issue_wakeup SET enabled=false,disabled_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE issue_id= @issue_id AND disabled_at IS NULL AND system_rule IS NULL AND followup_instance_id IS NULL;
-- name: DisableIssueWakeupsByCreator :execrows
-- A departing member's wakeups would keep waking agents on their behalf.
UPDATE issue_wakeup SET enabled=false,disabled_at=clock_timestamp(),updated_at=clock_timestamp()
WHERE workspace_id= @workspace_id AND created_by= @created_by AND disabled_at IS NULL AND system_rule IS NULL;
-- name: CancelUnstartedIssueWakeupTasks :many
UPDATE agent_task_queue SET status='cancelled',completed_at=now(),error='Issue closed; wakeup disabled'
WHERE agent_task_queue.issue_id= @issue_id AND context->>'wakeup_id' IS NOT NULL AND status IN ('queued','deferred') AND started_at IS NULL
 AND NOT EXISTS(SELECT 1 FROM issue_wakeup w WHERE w.id::text=agent_task_queue.context->>'wakeup_id' AND w.followup_instance_id IS NOT NULL) RETURNING *;
-- name: RetireOutgoingStepWakeups :many
-- CHE-11108: when an issue leaves todo/in_progress into review/approved/closed,
-- disable non-observe author wakeups created during the outgoing step that
-- target an agent other than the new assignee and carry no cross-step
-- condition (until_status / until_issue / PR conflicts or merged watch).
UPDATE issue_wakeup
SET enabled=false,disabled_at=clock_timestamp(),paused_reason=NULL,next_fire_at=NULL,last_error='retired_on_step_change',updated_at=clock_timestamp()
WHERE issue_id= @issue_id
  AND (enabled OR paused_reason IS NOT NULL)
  AND disabled_at IS NULL AND timed_out_at IS NULL
  AND system_rule IS NULL AND followup_instance_id IS NULL
  AND COALESCE(purpose,'')<>'observe'
  AND workflow_step IN ('todo','in_progress')
  AND agent_id IS DISTINCT FROM sqlc.narg('new_assignee_agent_id')::uuid
  AND NOT (condition IS NOT NULL AND (
    (condition->>'type'='issue_field' AND condition->>'field'='status')
    OR condition->>'type'='other_issue'
    OR (condition->>'type'='pull_request' AND condition->>'event' IN ('conflicts','merged'))
  ))
RETURNING id;
-- name: CancelUnstartedRetiredWakeupTasks :many
UPDATE agent_task_queue SET status='cancelled',completed_at=now(),error= @reason::text
WHERE issue_id= @issue_id AND context->>'wakeup_id'=ANY(@wakeup_ids::text[])
  AND status IN ('queued','deferred') AND started_at IS NULL
RETURNING *;
-- name: ListInputWakeups :many
-- Scheduler lane 1: rules with unprocessed inputs (subscribed events,
-- condition hints, "wake now"). Deliberately not filtered by enabled: a once
-- rule that stopped still delivers the inputs it captured before stopping.
-- The subquery reads only pending rows (issue_wakeup_receipt_pending_idx).
-- Rules already visited in this pass are skipped.
SELECT w.* FROM issue_wakeup w
WHERE w.id IN (SELECT r.wakeup_id FROM issue_wakeup_receipt r WHERE r.processed_at IS NULL)
  AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR w.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
  AND NOT (w.id = ANY(@skip_ids::uuid[]))
  -- An instance a full aggregate counter delayed waits for its retry time.
  AND (w.aggregate_retry_at IS NULL OR w.aggregate_retry_at<=now())
  -- Inactive and paused projects freeze their issues' wakeups until resumed (CHE-11089).
  AND NOT EXISTS(SELECT 1 FROM issue ip JOIN project pp ON pp.id=ip.project_id AND pp.workspace_id=ip.workspace_id WHERE ip.id=w.issue_id AND pp.status IN ('paused','cancelled','completed'))
-- CHE-12223: rules an earlier capped pass already visited go last, so scan
-- progress rotates without a row write (the scheduler keeps the ids in memory).
ORDER BY (w.id = ANY(@visited_ids::uuid[])),w.updated_at,w.id LIMIT @row_limit;
-- name: ListDueWakeups :many
-- Scheduler lane 2: schedules, deadlines and condition checks that are due.
-- Rules already visited in this pass are skipped.
-- Shape (CHE-12116): one issue_wakeup scan whose OR arms each match a partial
-- index (issue_wakeup_due_idx, issue_wakeup_expiry_idx,
-- idx_issue_wakeup_paused_reason), so the planner reads the due rows once in a
-- BitmapOr and filters them in place. A UNION of ids joined back to
-- issue_wakeup re-read every candidate through issue_wakeup_id_idx and
-- scanned the due index twice. The arms need no UNION: the rate arm is NOT
-- enabled, the others are enabled.
-- Rate-paused PR rules recover by the clock, on any issue PR dispatch accepts
-- (everything but the closed category; see systemWakeupIssueActive). They are
-- few, so rate_paused resolves their issue check once from
-- idx_issue_wakeup_paused_reason and the scan probes its hash. A correlated
-- issue probe in the OR arm is costed for every scanned row.
WITH rate_paused AS MATERIALIZED (
 SELECT r.id FROM issue_wakeup r JOIN issue i ON i.id=r.issue_id AND i.workspace_id=r.workspace_id
 WHERE NOT r.enabled AND r.paused_reason='rate' AND r.system_rule IN ('pr_merged','pr_checks_failed','pr_needs_attention','pr_checks_passed','pr_dequeued')
  AND i.status<>'cancelled'
  AND NOT EXISTS(SELECT 1 FROM issue_status s WHERE s.workspace_id=i.workspace_id AND s.key=i.status AND s.category='closed')
)
SELECT w.* FROM issue_wakeup w
WHERE ((w.enabled AND w.next_fire_at<=now() AND (w.kind<>'event' OR w.condition IS NOT NULL))
    OR (w.enabled AND w.expires_at<=now())
    OR (NOT w.enabled AND w.paused_reason='rate' AND w.id IN (SELECT id FROM rate_paused)))
  AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR w.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
  AND NOT (w.id = ANY(@skip_ids::uuid[]))
  -- An instance a full aggregate counter delayed waits for its retry time.
  AND (w.aggregate_retry_at IS NULL OR w.aggregate_retry_at<=now())
  -- Inactive and paused projects freeze their issues' wakeups without rolling next_fire_at (CHE-11089).
  AND NOT EXISTS(SELECT 1 FROM issue ip JOIN project pp ON pp.id=ip.project_id AND pp.workspace_id=ip.workspace_id WHERE ip.id=w.issue_id AND pp.status IN ('paused','cancelled','completed'))
 -- A paused workspace (CHE-1727) is only scanned for what the pause settles:
 -- inputs to drop and recurring slots to skip. Overdue one-shots and conditions
 -- wait for the resume without crowding the bounded batch.
 AND (NOT EXISTS(SELECT 1 FROM workspace ws WHERE ws.id=w.workspace_id AND ws.settings->>'wakeups_paused'='true')
  -- Sub-issue and other condition hints stay pending through a pause: they only
  -- prompt an evaluation of what still holds on resume.
  OR EXISTS(SELECT 1 FROM issue_wakeup_receipt r WHERE r.wakeup_id=w.id AND r.processed_at IS NULL AND NOT (w.kind='at' AND r.event_type='time.due') AND NOT (w.condition IS NOT NULL AND r.event_type NOT IN ('condition.met','wakeup.timeout','wakeup.manual')))
  OR (w.enabled AND w.kind IN ('every','cron') AND w.next_fire_at<=now()))
-- CHE-5252: a due one-shot (kind 'at') goes first. Every dispatch re-stamps
-- updated_at, so a fresh one-shot sorted behind all older recurring rules and
-- waited out whole passes of them.
-- CHE-12223: rules an earlier capped pass already visited go last (see
-- ListInputWakeups); a due one-shot not yet visited still goes first.
ORDER BY (w.id = ANY(@visited_ids::uuid[])),(w.kind<>'at'),w.updated_at,w.id LIMIT @row_limit;
-- name: ListPendingWakeupInputGroups :many
-- Scheduler observability over unprocessed inputs, grouped per rule and by
-- whether a run still reserves them. Dispatch deliberately keeps some inputs
-- pending while a run holds them; these flags mirror its checks:
--  reserved:     a claim reserved them for a run that has not started and has
--                not ended (takenReceipts). A run that ended without starting
--                releases them, and one that started has them consumed on the
--                next dispatch, so both are backlog.
--  own_claimed:  the rule's own run is claimed (FindPendingWakeupTask).
--  user_waiting: a queued run of the rule's agent, run as its creator, will
--                take them along (hasWaitingRun). Platform rules wait for the
--                issue's current target instead; the caller resolves that.
-- Oldest groups first, one page at a time: the caller pages with the last
-- group's (oldest, wakeup_id, reserved) until a short page, so no group is
-- left unread however many there are.
WITH groups AS (
 SELECT w.id AS wakeup_id, w.issue_id, (w.system_rule IS NOT NULL)::bool AS system_rule,
  (r.task_id IS NOT NULL AND EXISTS (SELECT 1 FROM agent_task_queue t WHERE t.id=r.task_id
    AND t.started_at IS NULL AND t.status NOT IN ('running','completed','failed','cancelled')))::bool AS reserved,
  EXISTS (SELECT 1 FROM agent_task_queue t WHERE t.context->>'wakeup_id'=w.id::text AND t.status='dispatched')::bool AS own_claimed,
  (w.system_rule IS NULL AND EXISTS (SELECT 1 FROM agent_task_queue t WHERE t.issue_id=w.issue_id AND t.status='queued'
    AND t.agent_id=w.agent_id AND t.originator_user_id=w.created_by))::bool AS user_waiting,
  min(r.created_at)::timestamptz AS oldest, count(*)::int AS inputs
 FROM issue_wakeup_receipt r JOIN issue_wakeup w ON w.id=r.wakeup_id
 WHERE r.processed_at IS NULL
  AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR w.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
  AND NOT EXISTS(SELECT 1 FROM issue ip JOIN project pp ON pp.id=ip.project_id AND pp.workspace_id=ip.workspace_id WHERE ip.id=w.issue_id AND pp.status IN ('paused','cancelled','completed'))
 GROUP BY 1,2,3,4,5,6
)
SELECT g.wakeup_id, g.issue_id, g.system_rule, g.reserved, g.own_claimed, g.user_waiting, g.oldest, g.inputs FROM groups g
WHERE sqlc.narg('after_oldest')::timestamptz IS NULL
   OR (g.oldest, g.wakeup_id, g.reserved) > (sqlc.narg('after_oldest')::timestamptz, @after_wakeup_id::uuid, @after_reserved::bool)
ORDER BY g.oldest, g.wakeup_id, g.reserved LIMIT @page_size;
-- name: ListPendingWakeupReceipts :many
SELECT * FROM issue_wakeup_receipt WHERE wakeup_id= @wakeup_id AND revision= @revision AND processed_at IS NULL ORDER BY created_at,id LIMIT 100 FOR UPDATE;
-- name: ListWakeupReservingTasks :many
-- Every run that holds a pending input of this rule, once each. Not paged: the
-- fire cap counts all of them, however many inputs are pending.
SELECT t.* FROM agent_task_queue t WHERE t.id IN (
  SELECT DISTINCT r.task_id FROM issue_wakeup_receipt r
  WHERE r.wakeup_id= @wakeup_id AND r.revision= @revision AND r.processed_at IS NULL AND r.task_id IS NOT NULL
);

-- name: DeleteExpiredWakeupReceipts :execrows
-- Pending inputs are never expired. Bound work and avoid waiting on dispatch.
-- MATERIALIZED evaluates the batch once. As an IN subquery, a nested-loop plan
-- rescans it per outer row, skips the rows this DELETE already removed, and
-- slides the LIMIT window until every expired row is gone.
WITH batch AS MATERIALIZED (
 SELECT expired.id FROM issue_wakeup_receipt expired WHERE expired.processed_at < @cutoff
 ORDER BY expired.processed_at,expired.id LIMIT 1000 FOR UPDATE SKIP LOCKED
)
DELETE FROM issue_wakeup_receipt r USING batch WHERE r.id=batch.id;
-- name: RecordWakeupReceipt :one
INSERT INTO issue_wakeup_receipt(id,wakeup_id,revision,event_key,event_type,payload)
VALUES(@id,@wakeup_id,@revision,@event_key,@event_type,@payload)
ON CONFLICT(wakeup_id,revision,event_key) DO UPDATE SET event_key=EXCLUDED.event_key RETURNING *;
-- name: ConsumeWakeupReceipts :exec
-- Tying receipts to a task hands that task their taint (CHE-2216 plan 3.7; the
-- receipt keeps every comment it has held, migration 831). A new wakeup task and
-- a merge into a queued one both end here; the task trigger keeps what it had.
WITH receipt_taint AS (
 SELECT COALESCE(array_agg(DISTINCT x ORDER BY x),'{}')::text[] AS ids
 FROM issue_wakeup_receipt r,unnest(r.taint_ids) AS x WHERE r.id=ANY(@ids::uuid[])
), tainted AS (
 UPDATE agent_task_queue SET taint_ids=(SELECT ids FROM receipt_taint)
 WHERE id=sqlc.narg(task_id)::uuid AND cardinality((SELECT ids FROM receipt_taint))>0
)
UPDATE issue_wakeup_receipt SET task_id=sqlc.narg(task_id),processed_at=now() WHERE id=ANY(@ids::uuid[]);
-- name: MarkWakeupReceiptsDeferred :many
-- Active-run defer: stamps the facts a running target held back and returns
-- only those not stamped before, so the reason is recorded once per fact.
UPDATE issue_wakeup_receipt SET deferred_at=now() WHERE id=ANY(@ids::uuid[]) AND processed_at IS NULL AND deferred_at IS NULL RETURNING *;
-- name: ConsumeHandoffWakeupReceipts :exec
-- A write that handed the issue to an agent starts that agent's run after it
-- commits. Once the run exists, the agent's issue-event and comment receipts
-- from the same write are handled. A receipt that merged with earlier pending events keeps
-- its place, and a receipt already reserved by a run is left to that run.
UPDATE issue_wakeup_receipt r SET processed_at=now()
FROM issue_wakeup w
WHERE w.id=r.wakeup_id AND w.issue_id= @issue_id AND w.agent_id= @agent_id
  AND r.processed_at IS NULL AND r.task_id IS NULL
  AND (r.event_type LIKE 'issue.%' OR r.event_type = 'comment.created')
  AND r.payload->>'handoff_write'= @write::text
  AND COALESCE((r.payload->>'coalesced_count')::bigint,1)=1;
-- name: DiscardWakeupReceipts :exec
UPDATE issue_wakeup_receipt SET processed_at=now() WHERE wakeup_id= @id AND processed_at IS NULL;
-- name: AdvanceIssueWakeup :exec
-- Progress bookkeeping never lifts a pause: a paused or disabled row stays
-- off, so enabled, paused_reason and disabled_at cannot drift apart.
UPDATE issue_wakeup SET enabled= @enabled::bool AND paused_reason IS NULL AND disabled_at IS NULL,next_fire_at=sqlc.narg(next_fire_at),last_task_id=COALESCE(sqlc.narg(last_task_id),last_task_id),last_error=sqlc.narg(last_error),updated_at=clock_timestamp() WHERE id= @id
-- CHE-12223: a pass that leaves every bookkeeping column as it was writes
-- nothing, so a deferred or held wakeup no longer rewrites its row (and WAL)
-- on each scheduler pass.
AND (enabled IS DISTINCT FROM (@enabled::bool AND paused_reason IS NULL AND disabled_at IS NULL)
  OR next_fire_at IS DISTINCT FROM sqlc.narg(next_fire_at)
  OR last_error IS DISTINCT FROM sqlc.narg(last_error)
  OR (sqlc.narg(last_task_id)::uuid IS NOT NULL AND last_task_id IS DISTINCT FROM sqlc.narg(last_task_id)));
-- name: FindPendingWakeupTask :one
SELECT * FROM agent_task_queue WHERE context->>'wakeup_id'= @wakeup_id::text AND status IN ('queued','dispatched') ORDER BY created_at LIMIT 1 FOR UPDATE;

-- name: CreateWakeupTask :one
-- Fenced against workspace teardown: lock_task_owner_rows (migration 284)
-- locks the owners' workspace rows in the writer's own transaction and returns
-- false once they are gone, so this statement writes no row instead of stranding
-- a task in a workspace that has just been deleted (MUL-5999).
-- head_sha stamps the commit under review into the task's context JSONB so the
-- reviewer-loop dedup (HasPendingTaskForIssueAndAgent) can tell a pending run
-- against an OLD head apart from a fresh request against a NEW head (TEN-356).
-- Empty/absent head_sha leaves context NULL, preserving pre-TEN-356 behavior for
-- issues with no linked PR. Issue-linked tasks never hit quick-create context
-- parsing (parseQuickCreateContext short-circuits on IssueID.Valid), so this
-- key rides harmlessly alongside.
-- id is minted by the application as a UUIDv7 (pkg/dbid) so consecutive
-- enqueues cluster in a narrow contiguous primary-key range instead of
-- scattering across the B-tree. On a table with existing v4 ids, that range
-- is not necessarily the tree's right edge.
-- COALESCE keeps the column's gen_random_uuid() default reachable, so a caller
-- that passes no id still inserts — it just gets a random v4, exactly as before.
-- The same pattern is used by every INSERT listed in pkg/dbid's write table.
WITH enqueue_agent AS MATERIALIZED (
    SELECT a.id, COALESCE(a.runtime_id, sqlc.narg(runtime_id)::uuid) AS runtime_id
    FROM agent a
    WHERE a.id = sqlc.arg(agent_id)
      AND lock_task_owner_rows(a.id, sqlc.narg(issue_id), COALESCE(a.runtime_id, sqlc.narg(runtime_id)::uuid))
    FOR KEY SHARE OF a
)
INSERT INTO agent_task_queue (
    agent_id, runtime_id, issue_id, status, priority, trigger_comment_id,
    coalesced_comment_ids, trigger_summary, force_fresh_session, is_leader_task, handoff_note,
    squad_id, usage_squad_id, context, originator_user_id, accountable_user_id, runtime_mcp_overlay, runtime_connected_apps,
    originator_source, delegated_from_task_id, rule_version_id, rerun_of_task_id, trigger_evidence_kind, trigger_evidence_ref_id,
    workflow_step, id
)
SELECT
    sqlc.arg(agent_id), enqueue_agent.runtime_id, sqlc.narg(issue_id), 'queued', sqlc.arg(priority), sqlc.narg(trigger_comment_id),
    COALESCE(sqlc.narg(coalesced_comment_ids)::uuid[], '{}'),
    sqlc.narg(trigger_summary),
    COALESCE(sqlc.narg('force_fresh_session')::boolean, FALSE),
    COALESCE(sqlc.narg('is_leader_task')::boolean, FALSE),
    sqlc.narg(handoff_note),
    sqlc.narg(squad_id),
    sqlc.narg(usage_squad_id),
    CASE
        WHEN COALESCE(sqlc.narg('head_sha')::text, '') <> ''
        THEN jsonb_build_object('head_sha', sqlc.narg('head_sha')::text)
        ELSE '{}'::jsonb
    END || @wakeup_context::jsonb,
    sqlc.narg(originator_user_id),
    sqlc.narg(accountable_user_id),
    sqlc.narg(runtime_mcp_overlay),
    sqlc.narg(runtime_connected_apps),
    sqlc.narg(originator_source),
    sqlc.narg(delegated_from_task_id),
    sqlc.narg(rule_version_id),
    sqlc.narg(rerun_of_task_id),
    sqlc.narg(trigger_evidence_kind),
    sqlc.narg(trigger_evidence_ref_id),
    -- The workflow step this run works on (MUL-7420). A wakeup an agent run
    -- registered works on the issue's status at registration (wakeup_step,
    -- migration 801): a status change it makes after someone else moved the
    -- issue is refused like the registering run's would be. It is not the
    -- registering run's own step, because a run that was already stale when it
    -- registered would pass that stale step down every wakeup chain and every
    -- status change would be refused (CHE-2298). Rows from before migration 801
    -- keep copying the registering run's step. A wakeup a member registered
    -- starts from the issue's status.
    COALESCE(
        sqlc.narg(wakeup_step)::text,
        (SELECT s.workflow_step FROM agent_task_queue s WHERE s.id = sqlc.narg(delegated_from_task_id) AND s.issue_id = sqlc.narg(issue_id)),
        (SELECT i.status FROM issue i WHERE i.id = sqlc.narg(issue_id))
    ),
    COALESCE(sqlc.narg('id')::uuid, gen_random_uuid())
FROM enqueue_agent
RETURNING *;

-- name: LocklessWakeup :one
SELECT * FROM issue_wakeup WHERE id= @id;

-- name: ReplaceWakeupEvidence :one
UPDATE agent_task_queue SET handoff_note=sqlc.narg(handoff_note), context=COALESCE(context,'{}'::jsonb) || jsonb_build_object('wakeup_evidence', @wakeup_evidence::jsonb) WHERE id= @id AND status='queued' RETURNING *;
-- name: NoteWakeupFailure :exec
UPDATE issue_wakeup SET last_error=sqlc.narg(last_error),updated_at=clock_timestamp() WHERE id= @id;

-- name: SetWakeupMutationSource :exec
SELECT set_config('multica.actor_type', @actor_type::text, true),
       set_config('multica.actor_id', @actor_id::text, true),
       set_config('multica.source_task_id', @source_task_id::text, true);
-- name: MarkWakeupTimedOut :exec
-- The deadline ended the rule. disabled_at stays NULL: a timeout run created in
-- the same transaction must remain claimable, and the rule reads as timed out,
-- not as turned off by a person.
UPDATE issue_wakeup SET enabled=false,next_fire_at=NULL,timed_out_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id= @id;

-- name: SetWakeupConditionState :exec
UPDATE issue_wakeup SET condition_state= @condition_state,next_fire_at=sqlc.narg(next_fire_at),updated_at=clock_timestamp() WHERE id= @id;

-- name: PauseIssueWakeup :exec
-- The platform stopped a rule. A detected loop or burst also sets disabled_at
-- so queued runs of this rule can no longer be claimed; hitting the cap does
-- not, because the run that reached it is legitimate.
UPDATE issue_wakeup SET enabled=false,next_fire_at=NULL,paused_reason= @paused_reason,
 disabled_at=CASE WHEN @block_runs::bool THEN COALESCE(disabled_at,clock_timestamp()) ELSE disabled_at END,
 updated_at=clock_timestamp() WHERE id= @id;

-- name: DisableGuardBlockedWakeup :one
-- CHE-6193: a run guard refused the rule's run. Disable it once; a rule that is
-- already off or paused returns no row, so only one timeline line is written.
-- next_fire_at stays, so a re-enabled schedule rule fires at once, not never.
UPDATE issue_wakeup SET enabled=false,paused_reason= @paused_reason,last_error=NULL,updated_at=clock_timestamp()
WHERE id= @id AND enabled AND paused_reason IS NULL
RETURNING *;

-- name: ResumeGuardPausedWakeups :execrows
-- Re-enable the issue's rules a guard paused for this reason (a budget raise).
UPDATE issue_wakeup SET enabled=true,paused_reason=NULL,updated_at=clock_timestamp()
WHERE issue_id= @issue_id AND NOT enabled AND paused_reason= @paused_reason;

-- name: ResumeGuardPausedWakeup :execrows
-- Re-enable one rule while it still carries the pause the caller judged.
UPDATE issue_wakeup SET enabled=true,paused_reason=NULL,updated_at=clock_timestamp()
WHERE id= @id AND NOT enabled AND paused_reason= @paused_reason;

-- name: ListWeeklyGuardPausedWakeups :many
-- Rules the weekly run guard paused, oldest pause first, for the resume sweep.
-- One page per call: the caller walks the set across passes (CHE-6193).
SELECT * FROM issue_wakeup
WHERE NOT enabled AND paused_reason='weekly_run_guard'
 AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
 AND (sqlc.narg('after_updated_at')::timestamptz IS NULL OR (updated_at,id) > (sqlc.narg('after_updated_at')::timestamptz, sqlc.narg('after_id')::uuid))
ORDER BY updated_at,id LIMIT @page_size::int;

-- name: ResumeRateLimitedSystemWakeup :execrows
-- The only way out of a rate pause: one statement clears the pause and its
-- run block together, and only while the rolling limit has room. Manual,
-- loop and max_fires pauses never match.
UPDATE issue_wakeup w SET enabled=true,paused_reason=NULL,disabled_at=NULL,updated_at=clock_timestamp()
WHERE w.id= @id AND w.system_rule IN ('pr_merged','pr_checks_failed','pr_needs_attention','pr_checks_passed','pr_dequeued') AND w.paused_reason='rate'
 AND (SELECT count(*) FROM agent_task_queue t WHERE t.context->>'wakeup_id'=w.id::text AND t.issue_id=w.issue_id AND t.created_at> @since) < @max_runs::bigint;

-- name: CountWakeupFires :exec
UPDATE issue_wakeup SET fire_count=fire_count+1 WHERE id= @id;

-- name: CountRecentWakeupTasks :one
SELECT count(*) FROM agent_task_queue WHERE context->>'wakeup_id'= @wakeup_id::text AND issue_id= @issue_id AND created_at> @since;

-- name: ListWakeupChains :many
-- Rules whose runs produced the source events, including rules further up
-- each run's own trigger chain.
SELECT id,COALESCE(context->>'wakeup_id','')::text AS wakeup_id,COALESCE(context->'wakeup_chain','[]'::jsonb)::jsonb AS chain
FROM agent_task_queue WHERE id=ANY(@ids::uuid[]);

-- name: ListWakeupRuns :many
-- The rule's latest fires with what triggered each one, a check-in note when
-- the run ended silently, and whether it left a comment. A fire the platform
-- skipped (CHE-4984) has no run: it shows as status 'skipped' with its reason.
SELECT id,status,created_at,started_at,completed_at,checkin_note,triggers,commented FROM (
 SELECT t.id,t.status,t.created_at,t.started_at,t.completed_at,
  COALESCE(t.context->'wakeup_checkin'->>'note','')::text AS checkin_note,
  COALESCE((SELECT array_agg(DISTINCT f->>'event_type') FROM jsonb_array_elements(CASE WHEN jsonb_typeof(t.context->'wakeup_evidence'->'facts')='array' THEN t.context->'wakeup_evidence'->'facts' ELSE '[]'::jsonb END) f),'{}')::text[] AS triggers,
  EXISTS(SELECT 1 FROM comment c WHERE c.issue_id=t.issue_id AND c.source_task_id=t.id)::bool AS commented
 FROM agent_task_queue t WHERE t.context->>'wakeup_id'= @wakeup_id::text AND t.issue_id= @issue_id
 UNION ALL
 SELECT a.id,'skipped'::text,a.created_at,NULL::timestamptz,NULL::timestamptz,
  COALESCE(a.details->>'reason','')::text,'{}'::text[],false::bool
 FROM activity_log a WHERE a.action='wakeup_skipped' AND a.issue_id= @issue_id AND a.details->'wakeup'->>'id'= @wakeup_id::text
) runs
ORDER BY created_at DESC,id DESC LIMIT 10;

-- name: DeleteIssueWakeupReceipts :exec
DELETE FROM issue_wakeup_receipt WHERE wakeup_id= @id;

-- name: DeleteIssueWakeupPRLedger :exec
DELETE FROM issue_wakeup_pr_event WHERE wakeup_id= @id;

-- name: DeleteIssueWakeup :exec
DELETE FROM issue_wakeup WHERE id= @id AND issue_id= @issue_id;

-- name: ListPausedWakeupIssues :many
-- Rules the platform paused on open issues, for board cues and the
-- workspace banner. Access follows shared issue visibility.
SELECT w.issue_id,w.id,w.agent_id,w.paused_reason
FROM issue_wakeup w JOIN issue i ON i.id=w.issue_id AND i.workspace_id=w.workspace_id
WHERE w.workspace_id= @workspace_id AND NOT w.enabled AND w.paused_reason IN ('loop','rate','max_fires')
 -- MUL-8472: private projects the caller cannot see.
 AND (sqlc.narg('hidden_project_ids')::uuid[] IS NULL OR NOT (COALESCE(i.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY(sqlc.narg('hidden_project_ids')::uuid[])))
 AND i.status NOT IN ('done','cancelled')
 AND NOT EXISTS(SELECT 1 FROM issue_status s WHERE s.workspace_id=i.workspace_id AND s.key=i.status AND s.category IN ('done','closed'))
ORDER BY w.updated_at DESC LIMIT 200;

-- name: FindWaitingIssueRun :one
-- A run of the agent on the issue that has not been claimed and runs as this
-- person. A rule that fires meanwhile keeps its inputs for that run instead
-- of queuing another.
SELECT id FROM agent_task_queue WHERE issue_id= @issue_id AND agent_id= @agent_id AND status='queued'
 AND originator_user_id= @originator_user_id::uuid ORDER BY created_at,id LIMIT 1;

-- name: ListWaitingWakeups :many
-- Rules on the issue with inputs a run of this agent can take along: the
-- agent's own rules and the platform's. Read without locks; each one is
-- locked and checked again before it joins.
SELECT w.id FROM issue_wakeup w
WHERE w.issue_id= @issue_id AND (w.agent_id= @agent_id OR w.system_rule IS NOT NULL) AND w.disabled_at IS NULL
 AND EXISTS(SELECT 1 FROM issue_wakeup_receipt r WHERE r.wakeup_id=w.id AND r.revision=w.revision AND r.processed_at IS NULL
  AND (w.condition IS NULL OR r.event_type IN ('condition.met','wakeup.timeout','wakeup.manual')))
ORDER BY w.created_at,w.id;

-- name: TryLockIssueWakeup :one
-- A rule another writer holds is skipped; it keeps its inputs.
SELECT * FROM issue_wakeup WHERE id= @id FOR UPDATE SKIP LOCKED;

-- name: ReserveWakeupReceipts :exec
-- A run being claimed takes these inputs along. They stay pending: they count
-- as handled once that run starts, and go back to the rule if it never does.
UPDATE issue_wakeup_receipt SET task_id= @task_id WHERE id=ANY(@ids::uuid[]) AND processed_at IS NULL;

-- name: ReleaseWakeupReceipts :exec
UPDATE issue_wakeup_receipt SET task_id=NULL WHERE id=ANY(@ids::uuid[]) AND processed_at IS NULL;

-- name: SetClaimedTaskContext :one
-- Only the claim being answered may change its task's context.
UPDATE agent_task_queue SET context= @context::jsonb
WHERE id= @id AND status='dispatched' AND dispatched_at= @dispatched_at RETURNING *;

-- name: CountActiveIssueRunsOfAgent :one
-- How many of these runs are the agent's own runs on this issue that have
-- not finished: the run that made a change still knows about it.
SELECT count(*) FROM agent_task_queue WHERE id=ANY(@ids::uuid[]) AND agent_id= @agent_id AND issue_id= @issue_id
 AND status IN ('dispatched','running','waiting_local_directory');
-- name: WorkspaceWakeupsPaused :one
SELECT COALESCE(settings->>'wakeups_paused'='true',false)::bool FROM workspace WHERE id= @id;
-- name: DropPausedWakeupReceipts :execrows
-- A pause consumes what arrives meanwhile and records why. A person's manual
-- trigger, a one-shot's due time and the hints of a condition rule are not
-- dropped: a hint only prompts an evaluation of what still holds.
UPDATE issue_wakeup_receipt r SET processed_at=now(),payload=r.payload||'{"outcome":"paused"}'::jsonb
FROM issue_wakeup w
WHERE r.wakeup_id=w.id AND w.id= @id AND r.processed_at IS NULL AND r.event_type<>'wakeup.manual'
 AND NOT (r.event_type='time.due' AND w.kind='at') AND NOT (w.condition IS NOT NULL AND r.event_type NOT IN ('condition.met','wakeup.timeout','wakeup.manual'));
-- name: CountPendingManualWakeupReceipts :one
SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id= @id AND processed_at IS NULL AND event_type='wakeup.manual';
-- name: DropPausedWorkspaceReceipts :execrows
-- Resume settles what the pause dropped before any dispatch tick can replay it
-- (CHE-1727). Same rule as DropPausedWakeupReceipts, for every rule of the workspace.
UPDATE issue_wakeup_receipt r SET processed_at=now(),payload=r.payload||'{"outcome":"paused"}'::jsonb
FROM issue_wakeup w
WHERE r.wakeup_id=w.id AND w.workspace_id= @workspace_id AND r.processed_at IS NULL
 AND r.event_type<>'wakeup.manual' AND NOT (r.event_type='time.due' AND w.kind='at')
 AND NOT (w.condition IS NOT NULL AND r.event_type NOT IN ('condition.met','wakeup.timeout','wakeup.manual'));
-- name: ListOverdueRecurringWakeups :many
SELECT * FROM issue_wakeup WHERE workspace_id= @workspace_id AND enabled AND kind IN ('every','cron') AND next_fire_at<=now();
-- name: WorkspaceWakeupsPausedShared :one
-- Reads the pause and the last resume time under a KEY SHARE lock on the
-- workspace row, held to the end of the dispatch transaction: a pause or resume
-- writer takes FOR UPDATE, so the answer cannot go stale before the enqueue
-- (CHE-1727).
SELECT COALESCE(settings->>'wakeups_paused'='true',false)::bool AS paused,
 (CASE WHEN settings->>'wakeups_resumed_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T' THEN (settings->>'wakeups_resumed_at')::timestamptz END)::timestamptz AS resumed_at
FROM workspace WHERE id= @id FOR KEY SHARE;
-- name: DropLatePausedReceipts :execrows
-- A producer that takes no workspace lock (an issue or task update) can commit
-- a receipt after the resume swept. Its event time says it arrived while the
-- workspace was paused, so it is dropped like the others. The event time is the
-- later of the insert and the payload's occurred_at, which a merged receipt
-- carries for its latest event, so a real event after the resume that merged
-- into a late paused receipt is kept (CHE-1727).
UPDATE issue_wakeup_receipt r SET processed_at=now(),payload=r.payload||'{"outcome":"paused"}'::jsonb
FROM issue_wakeup w
WHERE r.wakeup_id=w.id AND w.id= @id AND r.processed_at IS NULL AND r.event_type<>'wakeup.manual'
 AND NOT (r.event_type='time.due' AND w.kind='at')
 AND NOT (w.condition IS NOT NULL AND r.event_type NOT IN ('condition.met','wakeup.timeout','wakeup.manual'))
 AND GREATEST(r.created_at, CASE WHEN r.payload->>'occurred_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}[T ]' THEN (r.payload->>'occurred_at')::timestamptz END) < @resumed_at::timestamptz;
-- name: StampWakeupsResumed :exec
-- The resume time, from the database clock, that DropLatePausedReceipts compares
-- against. The settings blob may not be an object in a legacy workspace.
UPDATE workspace SET settings=jsonb_set(settings,'{wakeups_resumed_at}',to_jsonb(to_char(clock_timestamp() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')))
WHERE id= @id AND jsonb_typeof(settings)='object';

-- name: GetWakeupDecisionRequest :one
-- A request a wakeup may bind to (CHE-3345 S1): on this issue, in the asked or
-- answered state. The caller compares the member and the workspace.
SELECT id, workspace_id, issue_id, human_user_id, status, origin FROM decision_request
WHERE id = @id AND issue_id = @issue_id AND workspace_id = @workspace_id
  AND ((status = 'open' AND origin = 'asked') OR status = 'answered');

-- name: DetachWakeupsFromComments :exec
-- A wakeup outlives the comment it was scheduled from. Its runs carry that
-- comment as their trigger, which must exist, so a deleted comment is dropped
-- from the rule instead.
UPDATE issue_wakeup SET parent_comment_id=NULL
WHERE workspace_id= @workspace_id AND parent_comment_id=ANY(@comment_ids::uuid[]);

-- name: RepointReassignedWakeups :many
-- CHE-12142: an issue moved from agent A to agent B. A's live issue-scoped
-- wakeups follow it to B. Wakeups aimed at any other agent, system rules and
-- waiver follow-ups are left alone. revision is not bumped: pending receipts
-- are keyed to it.
UPDATE issue_wakeup SET agent_id= @new_agent_id,updated_at=clock_timestamp()
WHERE issue_id= @issue_id AND agent_id= @old_agent_id
  AND disabled_at IS NULL AND system_rule IS NULL AND followup_instance_id IS NULL
RETURNING id;
-- name: CancelUnstartedReassignedTasks :many
-- CHE-12142: the previous assignee's not-yet-started assignment runs and runs
-- of the wakeups that moved to the new assignee. Running work, comment and
-- mention runs are not touched, nor is an assignment run that absorbed a
-- mention (CHE-12369: its coalesced_comment_ids are the only copy).
-- CHE-12527: failure_reason names the cause, so a run withdrawn this way
-- reads as superseded, not as an unexplained cancel.
UPDATE agent_task_queue SET status='cancelled',completed_at=now(),prepare_lease_expires_at=NULL,
  cancelled_by_type='system',cancelled_by_id=NULL,cancelled_by_name=NULL,error='Issue reassigned',
  failure_reason='superseded_by_reassignment'
WHERE issue_id= @issue_id AND agent_id= @old_agent_id
  AND status IN ('queued','deferred') AND started_at IS NULL
  AND ((trigger_evidence_kind='issue_assignment' AND COALESCE(cardinality(coalesced_comment_ids),0)=0) OR context->>'wakeup_id'=ANY(@wakeup_ids::text[]))
RETURNING *;
-- name: ReopenFiringsOfTasks :exec
-- CHE-12142: a cancelled queued run never delivered its firing. Its receipts go
-- back to the rule (even if dispatch already consumed them) and a moved rule
-- that ended after that firing is rearmed, so the new assignee still gets it
-- once.
WITH r AS (
 UPDATE issue_wakeup_receipt SET task_id=NULL,processed_at=NULL
 WHERE task_id=ANY(@task_ids::uuid[]) RETURNING id
)
UPDATE issue_wakeup w SET enabled=true,paused_reason=NULL,next_fire_at=clock_timestamp(),
 fire_count=GREATEST(w.fire_count-1,0),last_task_id=NULL,updated_at=clock_timestamp()
WHERE w.id=ANY(@wakeup_ids::uuid[]) AND w.disabled_at IS NULL AND w.system_rule IS NULL
 AND w.last_task_id=ANY(@task_ids::uuid[]);
