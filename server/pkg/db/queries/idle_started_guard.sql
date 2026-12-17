-- name: ListIdleStartedGuardWorkspaces :many
SELECT id, settings FROM workspace
WHERE COALESCE(
  NULLIF(settings -> 'run_guards' ->> 'stall', ''),
  settings -> 'idle_started_guard' ->> 'mode'
) IN ('warn', 'shadow', 'block', 'act');

-- name: ListStepWatchdogOnWorkspaces :many
-- Workspaces where step_watchdog.mode is explicitly on; independent of the
-- legacy idle_started_guard mode.
SELECT id, settings FROM workspace
WHERE settings -> 'step_watchdog' ->> 'mode' = 'on';

-- name: ListIdleStartedGuardIssues :many
-- Main scan. idle_since is the newest human or agent signal on the issue; system
-- comments, system activity and metadata writes never count, so the guard's own
-- writes cannot reset the clock. Issues that already carry an issue_idle_guard episode
-- are skipped. Any agent-owned continuation excludes the issue. issue_id narrows
-- the scan to one issue: act mode re-runs it under the issue lock. episode keeps
-- an issue that carries an issue_idle_guard receipt, for re-checking its own episode.
-- An open decision request under 72 h old on an issue with no park record is a
-- continuation too: the answer wakes the asker (CHE-6460 D1d).
-- An open child excludes its parent only while the child has a continuation of
-- its own (active task, firing wakeup, PENDING PR check or fresh decision
-- request); a blocked or parked child with none leaves the parent idle (CHE-12237).
-- An issue that a scheduled autopilot created more than 7 days ago is never
-- idle-guarded: a dead recurring report must not wake an agent. Issues made by
-- other automation (CI repair) have no autopilot origin and stay guarded.
SELECT i.id, i.workspace_id, i.status, clock.idle_since::timestamptz AS idle_since
FROM issue i
CROSS JOIN LATERAL (
  SELECT GREATEST(
    i.created_at,
    (SELECT max(c.created_at) FROM comment c
      WHERE c.issue_id = i.id AND c.deleted_at IS NULL AND c.author_type <> 'system'),
    (SELECT max(GREATEST(t.created_at, t.completed_at)) FROM agent_task_queue t WHERE t.issue_id = i.id),
    (SELECT max(a.created_at) FROM activity_log a
      WHERE a.issue_id = i.id AND a.actor_type IN ('member', 'agent') AND a.action <> 'workflow_role')
  ) AS idle_since
) clock
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('issue_id')::uuid IS NULL OR i.id = sqlc.narg('issue_id')::uuid)
  AND i.status = ANY (sqlc.arg('statuses')::text[])
  AND (sqlc.narg('episode')::bool IS TRUE OR NOT EXISTS (SELECT 1 FROM issue_idle_guard g WHERE g.issue_id = i.id))
  AND clock.idle_since <= now() - make_interval(secs => sqlc.arg('after_seconds')::float8)
  AND NOT EXISTS (
    SELECT 1 FROM agent_task_queue t
    WHERE t.issue_id = i.id AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory'))
  AND NOT EXISTS (
    SELECT 1 FROM issue_wakeup w
    WHERE w.issue_id = i.id AND w.enabled AND w.paused_reason IS NULL
      AND (
        (w.system_rule IS NULL AND w.kind IN ('at', 'every', 'cron') AND w.next_fire_at IS NOT NULL)
        OR (w.system_rule IS NULL AND w.kind = 'event' AND w.condition IS NULL
            AND (w.filter_actor_type = 'agent'
                 OR (w.filter_actor_type IS NULL
                     AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'comment.%'))))
        OR (w.system_rule IS NULL AND w.condition ->> 'type' IN ('children_done', 'pull_request', 'github_run', 'other_issue'))
        OR (w.system_rule LIKE 'pr\_%' AND EXISTS (
              SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
              WHERE ip.issue_id = i.id AND p.state IN ('open', 'draft')))
      ))
  AND NOT EXISTS (
    SELECT 1 FROM issue child
    WHERE child.parent_issue_id = i.id AND child.status NOT IN ('done', 'cancelled')
      AND NOT EXISTS (
        SELECT 1 FROM issue_status s
        WHERE s.workspace_id = child.workspace_id AND s.key = child.status AND s.category IN ('done', 'closed'))
      AND (
        EXISTS (
          SELECT 1 FROM agent_task_queue t
          WHERE t.issue_id = child.id AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory'))
        OR EXISTS (
          SELECT 1 FROM issue_wakeup w
          WHERE w.issue_id = child.id AND w.enabled AND w.paused_reason IS NULL
            AND (
              (w.system_rule IS NULL AND w.kind IN ('at', 'every', 'cron') AND w.next_fire_at IS NOT NULL)
              OR (w.system_rule IS NULL AND w.kind = 'event' AND w.condition IS NULL
                  AND (w.filter_actor_type = 'agent'
                       OR (w.filter_actor_type IS NULL
                           AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'comment.%'))))
              OR (w.system_rule IS NULL AND w.condition ->> 'type' IN ('children_done', 'pull_request', 'github_run', 'other_issue'))
              OR (w.system_rule LIKE 'pr\_%' AND EXISTS (
                    SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
                    WHERE ip.issue_id = child.id AND p.state IN ('open', 'draft')))
            ))
        OR EXISTS (
          SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
          WHERE ip.issue_id = child.id AND p.state IN ('open', 'draft') AND p.checks_rollup_state = 'PENDING')
        OR EXISTS (
          SELECT 1 FROM decision_request r
          WHERE r.issue_id = child.id AND r.status = 'open' AND r.created_at > now() - interval '72 hours'
            AND NOT EXISTS (SELECT 1 FROM issue_decision_park d WHERE d.issue_id = child.id))))
  AND NOT EXISTS (
    SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
    WHERE ip.issue_id = i.id AND p.state IN ('open', 'draft') AND p.checks_rollup_state = 'PENDING')
  AND NOT EXISTS (
    SELECT 1 FROM decision_request r
    WHERE r.issue_id = i.id AND r.status = 'open' AND r.created_at > now() - interval '72 hours'
      AND NOT EXISTS (SELECT 1 FROM issue_decision_park d WHERE d.issue_id = i.id))
  AND NOT EXISTS (
    SELECT 1 FROM project p
    WHERE p.id = i.project_id AND p.workspace_id = i.workspace_id
      AND p.status IN ('paused', 'cancelled', 'completed'))
  AND NOT (
    i.origin_type = 'autopilot'
    AND i.created_at < now() - interval '7 days'
    AND EXISTS (
      SELECT 1 FROM autopilot_trigger t
      WHERE t.autopilot_id = i.origin_id AND t.kind = 'schedule'))
ORDER BY clock.idle_since, i.id;

-- name: IdleStartedGuardHumanWait :one
-- Human-wait evidence, named: an enabled member-filtered event wakeup, or a
-- newest non-system comment that an agent wrote to a member by mention. Empty
-- when neither is there.
SELECT COALESCE(
  (SELECT 'member-filtered wakeup ' || w.id::text
    FROM issue_wakeup w
    WHERE w.issue_id = sqlc.arg('issue_id') AND w.enabled AND w.paused_reason IS NULL
      AND w.system_rule IS NULL AND w.kind = 'event' AND w.filter_actor_type = 'member'
    ORDER BY w.id LIMIT 1),
  (SELECT 'member mention in the newest comment'
    FROM (
      SELECT c.author_type, c.content FROM comment c
      WHERE c.issue_id = sqlc.arg('issue_id') AND c.deleted_at IS NULL AND c.author_type <> 'system'
      ORDER BY c.created_at DESC, c.id DESC LIMIT 1) newest
    WHERE newest.author_type = 'agent' AND newest.content LIKE '%mention://member/%'),
  '')::text AS wait;

-- name: ListIdleStartedGuardEpisodes :many
-- Issues with an issue_idle_guard receipt that need another look: a notice owed, a
-- refused move to retry, or an issue that left the episode (a repair). A settled
-- receipt on an issue still where it settled is left alone. A move the guard
-- gave up on is settled until a person or an agent acts on the issue again: the
-- idle clock, not counting the alert task the guard queued itself, is then past
-- the idle time the receipt recorded.
SELECT i.id, i.workspace_id, i.status, sqlc.embed(g)
FROM issue i
JOIN issue_idle_guard g ON g.issue_id = i.id
CROSS JOIN LATERAL (
  SELECT GREATEST(
    i.created_at,
    (SELECT max(c.created_at) FROM comment c
      WHERE c.issue_id = i.id AND c.deleted_at IS NULL AND c.author_type <> 'system'),
    (SELECT max(GREATEST(t.created_at, t.completed_at)) FROM agent_task_queue t
      WHERE t.issue_id = i.id AND t.id::text IS DISTINCT FROM g.alert_id::text),
    (SELECT max(a.created_at) FROM activity_log a
      WHERE a.issue_id = i.id AND a.actor_type IN ('member', 'agent') AND a.action <> 'workflow_role')
  ) AS idle_since
) clock
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND NOT (
    i.status = g.to_status
    AND g.state IN ('notified', 'gave_up', 'resumed')
    AND g.moved_at IS NOT NULL)
  AND NOT (
    i.status = g.from_status
    AND g.state = 'gave_up'
    AND g.moved_at IS NULL
    AND clock.idle_since <= g.idle_since)
  AND NOT EXISTS (
    SELECT 1 FROM project p
    WHERE p.id = i.project_id AND p.workspace_id = i.workspace_id
      AND p.status IN ('paused', 'cancelled', 'completed'))
ORDER BY i.id;

-- name: GetIssueIdleGuard :one
SELECT * FROM issue_idle_guard WHERE workspace_id = $1 AND issue_id = $2;

-- name: UpsertIssueIdleGuard :exec
INSERT INTO issue_idle_guard (issue_id, workspace_id, state, kind, from_status, to_status, idle_since, moved_at,
                              attempts, alert_id, comment_id, error, alert_attempts, alert_at, alert_error)
VALUES (sqlc.arg('issue_id'), sqlc.arg('workspace_id'), sqlc.arg('state'), sqlc.arg('kind'), sqlc.arg('from_status'),
        sqlc.arg('to_status'), sqlc.arg('idle_since'), sqlc.arg('moved_at'), sqlc.arg('attempts'), sqlc.arg('alert_id'),
        sqlc.arg('comment_id'), sqlc.arg('error'), sqlc.arg('alert_attempts'), sqlc.arg('alert_at'), sqlc.arg('alert_error'))
ON CONFLICT (issue_id) DO UPDATE SET
    state = EXCLUDED.state, kind = EXCLUDED.kind, from_status = EXCLUDED.from_status, to_status = EXCLUDED.to_status,
    idle_since = EXCLUDED.idle_since, moved_at = EXCLUDED.moved_at, attempts = EXCLUDED.attempts,
    alert_id = EXCLUDED.alert_id, comment_id = EXCLUDED.comment_id, error = EXCLUDED.error,
    alert_attempts = EXCLUDED.alert_attempts, alert_at = EXCLUDED.alert_at, alert_error = EXCLUDED.alert_error;

-- name: DeleteIssueIdleGuard :exec
DELETE FROM issue_idle_guard WHERE workspace_id = $1 AND issue_id = $2;

-- name: ListCorrectedIdleStartedGuardIssues :many
-- CHE-11666: distinct corrected candidate branch gated behind explicit
-- step_watchdog.mode=on (or read-only shadow comparison). Fixes impossible
-- task-only event wakeups and blanket pr_% exemptions while preserving
-- genuine continuations, deferred tasks, explicit human waits, PENDING PR checks,
-- and self/parent delivery stops. Open children count only when live (CHE-12237).
SELECT i.id, i.workspace_id, i.status, clock.idle_since::timestamptz AS idle_since
FROM issue i
CROSS JOIN LATERAL (
  SELECT GREATEST(
    i.created_at,
    (SELECT max(c.created_at) FROM comment c
      WHERE c.issue_id = i.id AND c.deleted_at IS NULL AND c.author_type <> 'system'),
    (SELECT max(GREATEST(t.created_at, t.completed_at)) FROM agent_task_queue t WHERE t.issue_id = i.id),
    (SELECT max(a.created_at) FROM activity_log a
      WHERE a.issue_id = i.id AND a.actor_type IN ('member', 'agent') AND a.action <> 'workflow_role')
  ) AS idle_since
) clock
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('issue_id')::uuid IS NULL OR i.id = sqlc.narg('issue_id')::uuid)
  AND i.status = ANY (sqlc.arg('statuses')::text[])
  AND (sqlc.narg('episode')::bool IS TRUE OR NOT EXISTS (
    SELECT 1 FROM issue_idle_guard g
    WHERE g.issue_id = i.id
      AND (
        g.state <> 'resumed'
        OR g.moved_at IS NULL
        OR (
          i.status = g.to_status
          AND NOT EXISTS (
            SELECT 1 FROM activity_log a
            WHERE a.issue_id = i.id
              AND a.action = 'status_changed'
              AND a.created_at > g.moved_at
              AND COALESCE(a.details->>'from', '') IS DISTINCT FROM COALESCE(a.details->>'to', '')
              AND COALESCE(a.details->'trigger'->'cause'->>'kind', '') NOT IN (
                'idle_guard_recovery', 'idle_guard_recovery_hold', 'watchdog', 'step_watchdog_budget', 'workflow_remap'
              )
          )
        )
      )
  ))
  AND clock.idle_since <= now() - make_interval(secs => sqlc.arg('after_seconds')::float8)
  AND NOT EXISTS (
    SELECT 1 FROM agent_task_queue t
    WHERE t.issue_id = i.id AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory', 'deferred'))
  AND NOT EXISTS (
    SELECT 1 FROM issue_wakeup w
    WHERE w.issue_id = i.id AND w.enabled AND w.paused_reason IS NULL
      AND (
        (w.system_rule IS NULL AND w.kind IN ('at', 'every', 'cron') AND w.next_fire_at IS NOT NULL)
        OR (w.system_rule IS NULL AND w.kind = 'event' AND w.condition IS NULL
            AND (
              (w.filter_actor_type IN ('agent', 'member')
                AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'task.%'))
              OR (w.filter_actor_type IS NULL
                AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'comment.%' AND e NOT LIKE 'task.%'))
              OR ((w.filter_actor_type IS NULL OR w.filter_actor_type = 'agent')
                AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e LIKE 'task.%')
                AND EXISTS (
                  SELECT 1 FROM agent_task_queue t
                  WHERE t.issue_id = i.id
                    AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory', 'deferred')
                    AND (w.filter_task_id IS NULL OR t.id = w.filter_task_id)
                ))
            ))
        OR (w.system_rule IS NULL AND w.condition ->> 'type' IN ('children_done', 'pull_request', 'github_run', 'other_issue'))
      ))
  AND COALESCE(
    (SELECT c.author_type = 'agent' AND c.content LIKE '%mention://member/%'
     FROM comment c
     WHERE c.issue_id = i.id AND c.deleted_at IS NULL AND c.author_type <> 'system'
     ORDER BY c.created_at DESC, c.id DESC LIMIT 1),
    false) IS FALSE
  AND NOT EXISTS (
    SELECT 1 FROM issue child
    WHERE child.parent_issue_id = i.id AND child.status NOT IN ('done', 'cancelled')
      AND NOT EXISTS (
        SELECT 1 FROM issue_status s
        WHERE s.workspace_id = child.workspace_id AND s.key = child.status AND s.category IN ('done', 'closed'))
      AND (
        EXISTS (
          SELECT 1 FROM agent_task_queue t
          WHERE t.issue_id = child.id
            AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory', 'deferred'))
        OR EXISTS (
          SELECT 1 FROM issue_wakeup w
          WHERE w.issue_id = child.id AND w.enabled AND w.paused_reason IS NULL
            AND (
              (w.system_rule IS NULL AND w.kind IN ('at', 'every', 'cron') AND w.next_fire_at IS NOT NULL)
              OR (w.system_rule IS NULL AND w.kind = 'event' AND w.condition IS NULL
                  AND (
                    (w.filter_actor_type IN ('agent', 'member')
                      AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'task.%'))
                    OR (w.filter_actor_type IS NULL
                      AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e NOT LIKE 'comment.%' AND e NOT LIKE 'task.%'))
                    OR ((w.filter_actor_type IS NULL OR w.filter_actor_type = 'agent')
                      AND EXISTS (SELECT 1 FROM unnest(w.event_types) e WHERE e LIKE 'task.%')
                      AND EXISTS (
                        SELECT 1 FROM agent_task_queue t
                        WHERE t.issue_id = child.id
                          AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory', 'deferred')
                          AND (w.filter_task_id IS NULL OR t.id = w.filter_task_id)
                      ))
                  ))
              OR (w.system_rule IS NULL AND w.condition ->> 'type' IN ('children_done', 'pull_request', 'github_run', 'other_issue'))
            ))
        OR EXISTS (
          SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
          WHERE ip.issue_id = child.id AND p.state IN ('open', 'draft') AND p.checks_rollup_state = 'PENDING')
        OR EXISTS (
          SELECT 1 FROM decision_request r
          WHERE r.issue_id = child.id AND r.status = 'open' AND r.created_at > now() - interval '72 hours'
            AND NOT EXISTS (SELECT 1 FROM issue_decision_park d WHERE d.issue_id = child.id))))
  AND (
    -- CHE-11669: a PENDING/EXPECTED PR protects the issue. In agent_review only a
    -- usable snapshot does (current head, fetched within 30 minutes and not older
    -- than the PR update): stale proof is a candidate, so the classifier can
    -- refresh it or hold. A PR whose checks are fresh red on the current head
    -- also opens an agent_review issue despite a PENDING sibling; the recovery
    -- classifier returns that to the author. No other status gets the exception.
    NOT EXISTS (
      SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
      WHERE ip.issue_id = i.id AND p.state IN ('open', 'draft')
        AND p.checks_rollup_state IN ('PENDING', 'EXPECTED')
        AND (
          i.status <> 'agent_review'
          OR (p.snapshot_head_sha <> '' AND p.snapshot_head_sha = p.head_sha
              AND p.snapshot_fetched_at IS NOT NULL
              AND p.snapshot_fetched_at >= clock_timestamp() - interval '30 minutes'
              AND (p.pr_updated_at IS NULL OR p.snapshot_fetched_at >= p.pr_updated_at))))
    OR (i.status = 'agent_review' AND EXISTS (
      SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id
      WHERE ip.issue_id = i.id AND p.state IN ('open', 'draft')
        AND p.checks_rollup_state IN ('FAILURE', 'ERROR')
        AND p.snapshot_head_sha <> '' AND p.snapshot_head_sha = p.head_sha
        AND p.snapshot_fetched_at IS NOT NULL
        AND p.snapshot_fetched_at >= clock_timestamp() - interval '30 minutes'
        AND (p.pr_updated_at IS NULL OR p.snapshot_fetched_at >= p.pr_updated_at)))
  )
  AND NOT EXISTS (
    SELECT 1 FROM decision_request r
    WHERE r.issue_id = i.id AND r.status = 'open' AND r.created_at > now() - interval '72 hours'
      AND NOT EXISTS (SELECT 1 FROM issue_decision_park d WHERE d.issue_id = i.id))
  AND NOT EXISTS (
    SELECT 1 FROM project p
    WHERE p.id = i.project_id AND p.workspace_id = i.workspace_id
      AND p.status IN ('paused', 'cancelled', 'completed'))
  AND COALESCE(i.description, '') NOT LIKE sqlc.arg('stop_prefix')::text
  AND (i.metadata ->> 'delivery_stop' IS DISTINCT FROM 'stopped')
  AND (i.metadata -> 'delivery_stop' ->> 'state' IS DISTINCT FROM 'stopped')
  AND NOT EXISTS (
    SELECT 1 FROM issue p
    WHERE p.id = i.parent_issue_id
      AND (p.metadata ->> 'delivery_stop' = 'stopped'
           OR p.metadata -> 'delivery_stop' ->> 'state' = 'stopped'))
  AND NOT (
    i.origin_type = 'autopilot'
    AND i.created_at < now() - interval '7 days'
    AND EXISTS (
      SELECT 1 FROM autopilot_trigger t
      WHERE t.autopilot_id = i.origin_id AND t.kind = 'schedule'))
ORDER BY clock.idle_since, i.id;
