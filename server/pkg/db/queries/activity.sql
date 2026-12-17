-- name: ListActivitiesForIssue :many
-- The NEWEST $2 activities for an issue, returned in chronological order.
--
-- The cap has to bite at the OLD end, not the new one. The inner query takes
-- the window with the keyset ordering (created_at DESC, id DESC), which
-- idx_activity_log_issue_keyset (migration 068) satisfies without a sort step —
-- it is not an index-only scan, since the index does not cover the columns
-- SELECT * needs, so the heap is still read for the rows in the window. The
-- outer query re-sorts ascending so every caller keeps the chronological
-- contract it already had.
--
-- Capping with ORDER BY created_at ASC instead discards the newest rows, which
-- made a busy issue's timeline appear to stop at some point in the past with no
-- indication anything was missing. Activity is machine-paced (description
-- autosave, every agent run, status/assignee changes), so this was reachable in
-- normal use, not only on pathological issues (MUL-5492).
-- Legacy task_completed / task_failed rows are excluded at read time so
-- historical rows no longer consume the 2000-row cap or render redundant
-- empty-detail lines alongside first-class run blocks (MUL-11181).
SELECT * FROM (
    SELECT * FROM activity_log
    WHERE issue_id = $1
      AND action NOT IN ('task_completed', 'task_failed')
    ORDER BY created_at DESC, id DESC
    LIMIT $2
) AS recent
ORDER BY created_at ASC, id ASC;

-- name: GetActivity :one
SELECT * FROM activity_log
WHERE id = $1;

-- name: CreateActivity :one
INSERT INTO activity_log (
    workspace_id, issue_id, actor_type, actor_id, action, details, id, created_at
) VALUES ($1, $2, $3, $4, $5, $6, COALESCE(sqlc.narg('id')::uuid, gen_random_uuid()), COALESCE(sqlc.narg('created_at')::timestamptz, now()))
RETURNING *;

-- name: HasSquadLeaderNoActionEvaluationForTask :one
SELECT EXISTS (
  SELECT 1
  FROM activity_log
  WHERE issue_id = @issue_id
    AND actor_type = 'agent'
    AND actor_id = @agent_id
    AND action = 'squad_leader_evaluated'
    AND details->>'outcome' = 'no_action'
    AND details->>'task_id' = @task_id::text
) AS exists;

-- name: GetLastIssueStatusChange :one
-- Who last changed an issue's status, and to what: names the mover when an
-- agent's status change is refused because the issue left its step (MUL-7420).
SELECT actor_type, actor_id FROM activity_log
WHERE issue_id = @issue_id AND action = 'status_changed'
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: CountEntryGateWarnings :one
-- Entry-gate warnings already recorded for an issue and step: those for this
-- PR head, and all of them. The write holds the issue row lock, so the pair
-- decides, without a table of its own, whether this warning is new and
-- whether it is the step's first (CHE-2295).
SELECT (count(*) FILTER (WHERE details->>'head' = sqlc.arg('head')::text))::bigint AS same_head,
       count(*)::bigint AS total
FROM activity_log
WHERE issue_id = sqlc.arg('issue_id')::uuid
  AND action = 'entry_gate_warning'
  AND details->>'step' = sqlc.arg('step')::text;

-- name: ListIssueRunSkips :many
-- The runs the platform declined to start on an issue (CHE-4649), newest
-- first. They are no task rows, so the run list reads them from the activity.
SELECT id, created_at, details FROM activity_log
WHERE issue_id = $1 AND action = 'run_skipped'
ORDER BY created_at DESC
LIMIT 50;

-- name: GetIssueCandidateRoundStart :one
-- Timestamp of the newest candidate-round reset on an issue (CHE-11089): a
-- review verdict or reset, a return from a review/post-review step into a work
-- step, or an entry into in_progress from a pre-implementation step.
SELECT (max(a.created_at))::timestamptz AS round_start
FROM activity_log a
WHERE a.issue_id = @issue_id
  AND (
    a.action IN ('review_passed', 'review_changes_requested', 'review_rounds_capped', 'review_verdict_stale', 'review_superseded')
    OR (
      a.action = 'status_changed'
      AND (
        (COALESCE(a.details->>'from', '') IN ('agent_review', 'in_review', 'merged', 'approved', 'agent_accepted', 'done')
         AND COALESCE(a.details->>'to', '') NOT IN ('', 'agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked', 'done', 'cancelled'))
        OR (COALESCE(a.details->>'from', '') IN ('backlog', 'todo', 'investigating')
            AND a.details->>'to' = 'in_progress')
      )
    )
  );

-- name: ListIssueAuthorTasks :many
-- Every agent task on an issue that counts as authorship (CHE-7658 step 11):
-- all of them except a task whose every workflow_role row is a reviewer role or
-- a step after the work (a review, a decision, a merge, an acceptance, a block)
-- or no step at all (a wakeup run; CHE-9002), or a cancelled task that was
-- never dispatched or started. A legacy work-status row is ignored
-- only when an earlier role was non-authoring, the task did not chain into that
-- status, and the agent handed that status to another agent. A task with no row
-- counts (fail closed), as does direct or chained work. So does any task of the
-- agent that authored a linked PR, whatever its step: the task whose key ends the
-- PR branch, or one that ran on that branch before the PR opened (same match as
-- ListGitHubReviewAuthorCandidates). The lab inputs come from the task row: the
-- model the daemon applied and its runtime's provider.
-- in_active_round marks tasks created at or after the newest candidate-round
-- boundary (CHE-11089).
WITH round_boundary AS (
  SELECT max(a.created_at) AS round_start
  FROM activity_log a
  WHERE a.issue_id = @issue_id
    AND (
      a.action IN ('review_passed', 'review_changes_requested', 'review_rounds_capped', 'review_verdict_stale', 'review_superseded')
      OR (
        a.action = 'status_changed'
        AND (
          (COALESCE(a.details->>'from', '') IN ('agent_review', 'in_review', 'merged', 'approved', 'agent_accepted', 'done')
           AND COALESCE(a.details->>'to', '') NOT IN ('', 'agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked', 'done', 'cancelled'))
          OR (COALESCE(a.details->>'from', '') IN ('backlog', 'todo', 'investigating')
              AND a.details->>'to' = 'in_progress')
        )
      )
    )
)
SELECT t.id AS task_id, t.agent_id, COALESCE(r.provider, '')::text AS provider, COALESCE(t.applied_model, '')::text AS model,
       (rb.round_start IS NULL OR t.created_at >= rb.round_start)::bool AS in_active_round
FROM agent_task_queue t
CROSS JOIN round_boundary rb
LEFT JOIN agent_runtime r ON r.id = t.runtime_id
WHERE t.issue_id = @issue_id
  -- CHE-12738: a run that failed or was cancelled before the agent process
  -- launched (started_at IS NULL) ran no model turn and set no applied_model.
  -- It is no author-lab evidence: its empty model would read as lab "unknown"
  -- and refuse every cross-lab reviewer. A started run, or a run a linked PR
  -- matches by task key or branch, still counts (fail closed).
  AND NOT (
    t.status IN ('failed', 'cancelled') AND t.started_at IS NULL
    AND NOT EXISTS (
      SELECT 1 FROM issue_pull_request l JOIN github_pull_request p ON p.id = l.pull_request_id
      WHERE l.issue_id = t.issue_id AND p.branch IS NOT NULL AND p.branch <> ''
        AND (right(p.branch, 12) = right(replace(t.id::text, '-', ''), 12)
             OR (t.branch_name = p.branch AND t.created_at <= p.pr_created_at))
    )
  )
  -- Older wakeup runs may have acquired a misleading workflow_role only
  -- after a handoff. Classify them by the step at enqueue time instead.
  AND NOT (
    t.context->>'wakeup_id' IS NOT NULL
    AND EXISTS (
      SELECT 1
      FROM (
        SELECT CASE WHEN a.action = 'routed' THEN a.details->>'to_status' ELSE a.details->>'to' END AS status
        FROM activity_log a
        WHERE a.issue_id = t.issue_id
          AND a.action IN ('status_changed', 'routed')
          AND a.created_at <= t.created_at
        ORDER BY a.created_at DESC, a.id DESC
        LIMIT 1
      ) enqueue_step
      WHERE enqueue_step.status IN ('agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked')
    )
    AND NOT EXISTS (
      SELECT 1
      FROM activity_log chained
      WHERE chained.issue_id = t.issue_id
        AND chained.action = 'chained_run_entered'
        AND chained.details->>'task_id' = t.id::text
        AND COALESCE(chained.details->>'step', '') NOT IN ('', 'agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked')
    )
    AND NOT EXISTS (
      SELECT 1 FROM issue_pull_request l JOIN github_pull_request p ON p.id = l.pull_request_id
      WHERE l.issue_id = t.issue_id AND p.branch IS NOT NULL AND p.branch <> ''
        AND (right(p.branch, 12) = right(replace(t.id::text, '-', ''), 12)
             OR (t.branch_name = p.branch AND t.created_at <= p.pr_created_at))
    )
  )
  AND NOT (
    (
      (t.status = 'cancelled' AND t.dispatched_at IS NULL AND t.started_at IS NULL)
      OR (
        t.context->>'wakeup_id' IS NOT NULL
        AND EXISTS (
          SELECT 1
          FROM issue_wakeup iw
          WHERE iw.id::text = t.context->>'wakeup_id'
            AND iw.issue_id = t.issue_id
            AND iw.condition->>'type' = 'merge_eligibility'
        )
      )
      OR (
        EXISTS (SELECT 1 FROM activity_log a WHERE a.issue_id = t.issue_id AND a.action = 'workflow_role'
                  AND a.details->>'task_id' = t.id::text)
        AND NOT EXISTS (SELECT 1 FROM activity_log a WHERE a.issue_id = t.issue_id AND a.action = 'workflow_role'
                  AND a.details->>'task_id' = t.id::text
                  AND a.details->>'role' IS DISTINCT FROM 'reviewer'
                  AND COALESCE(a.details->>'status', '') NOT IN ('', 'agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked')
                  AND NOT (
                    (SELECT first_role.details->>'role' = 'reviewer'
                            OR COALESCE(first_role.details->>'status', '') IN ('agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked')
                     FROM activity_log first_role
                     WHERE first_role.issue_id = t.issue_id AND first_role.action = 'workflow_role'
                       AND first_role.details->>'task_id' = t.id::text
                     ORDER BY first_role.created_at, first_role.id
                     LIMIT 1)
                    AND NOT EXISTS (
                      SELECT 1 FROM activity_log chained
                      WHERE chained.issue_id = t.issue_id AND chained.action = 'chained_run_entered'
                        AND chained.details->>'task_id' = t.id::text
                        AND chained.details->>'step' = a.details->>'status'
                    )
                    AND (
                      EXISTS (
                      SELECT 1 FROM activity_log handoff
                      WHERE handoff.issue_id = t.issue_id AND handoff.action = 'status_changed'
                        AND handoff.actor_type = 'agent' AND handoff.actor_id = t.agent_id
                        AND handoff.created_at >= t.created_at
                        AND handoff.details->>'from' IN ('agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked')
                        AND handoff.details->>'to' = a.details->>'status'
                        AND handoff.details->>'handoff_to_id' IS NOT NULL
                        AND handoff.details->>'handoff_to_id' <> t.agent_id::text
                      ) OR EXISTS (
                      SELECT 1 FROM activity_log routed
                      WHERE routed.issue_id = t.issue_id AND routed.action = 'routed'
                        AND routed.actor_type = 'agent' AND routed.actor_id = t.agent_id
                        AND routed.created_at >= t.created_at
                        AND routed.details->>'from_status' IN ('agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked')
                        AND routed.details->>'to_status' = a.details->>'status'
                        AND routed.details->>'owner_type' = 'agent'
                        AND routed.details->>'owner_id' IS NOT NULL
                        AND routed.details->>'owner_id' <> t.agent_id::text
                      )
                    )
                  ))
      )
    )
    AND NOT EXISTS (
      SELECT 1 FROM issue_pull_request l JOIN github_pull_request p ON p.id = l.pull_request_id
      WHERE l.issue_id = t.issue_id AND p.branch IS NOT NULL AND p.branch <> ''
        AND (right(p.branch, 12) = right(replace(t.id::text, '-', ''), 12)
             OR (t.branch_name = p.branch AND t.created_at <= p.pr_created_at)))
  )
  -- Intake and router runs: the agent moved the issue out of backlog, todo,
  -- blocked, need_decision or investigating into a step another handler owns
  -- (in_progress, todo, blocked, backlog, need_decision, investigating).
  -- Fail closed: such a run is excluded only with proof of a different owner,
  -- a handoff_to_id or routed owner_id naming another agent in the same run's
  -- window. Without that proof it stays an author. It is still authorship if it
  -- also moved the issue to a review or acceptance step, chained into work,
  -- or authored a linked PR.
  AND NOT (
    EXISTS (
      SELECT 1 FROM activity_log a
      WHERE a.issue_id = t.issue_id AND a.actor_type = 'agent' AND a.actor_id = t.agent_id
        AND a.created_at >= t.created_at
        AND a.created_at < COALESCE((SELECT min(n.created_at) FROM agent_task_queue n
              WHERE n.issue_id = t.issue_id AND n.agent_id = t.agent_id AND n.created_at > t.created_at), 'infinity'::timestamptz)
        AND (
          (a.action = 'status_changed' AND COALESCE(a.details->>'handoff_to_id', '') NOT IN ('', t.agent_id::text))
          OR (a.action = 'routed' AND a.details->>'owner_type' = 'agent'
              AND COALESCE(a.details->>'owner_id', '') NOT IN ('', t.agent_id::text))
        )
    )
    AND EXISTS (
      SELECT 1 FROM activity_log a
      WHERE a.issue_id = t.issue_id AND a.actor_type = 'agent' AND a.actor_id = t.agent_id
        AND a.created_at >= t.created_at
        AND a.created_at < COALESCE((SELECT min(n.created_at) FROM agent_task_queue n
              WHERE n.issue_id = t.issue_id AND n.agent_id = t.agent_id AND n.created_at > t.created_at), 'infinity'::timestamptz)
        AND (
          (a.action = 'status_changed'
           AND COALESCE(a.details->>'from', '') IN ('backlog', 'todo', 'blocked', 'need_decision', 'investigating')
           AND COALESCE(a.details->>'to', '') IN ('in_progress', 'todo', 'blocked', 'backlog', 'need_decision', 'investigating'))
          OR (a.action = 'routed'
           AND COALESCE(a.details->>'from_status', '') IN ('backlog', 'todo', 'blocked', 'need_decision', 'investigating')
           AND COALESCE(a.details->>'to_status', '') IN ('in_progress', 'todo', 'blocked', 'backlog', 'need_decision', 'investigating'))
        )
    )
    AND NOT EXISTS (
      SELECT 1 FROM activity_log a
      WHERE a.issue_id = t.issue_id AND a.actor_type = 'agent' AND a.actor_id = t.agent_id
        AND a.created_at >= t.created_at
        AND a.created_at < COALESCE((SELECT min(n.created_at) FROM agent_task_queue n
              WHERE n.issue_id = t.issue_id AND n.agent_id = t.agent_id AND n.created_at > t.created_at), 'infinity'::timestamptz)
        AND (
          (a.action = 'status_changed'
           AND COALESCE(a.details->>'to', '') IN ('agent_review', 'in_review', 'merged', 'approved', 'agent_accepted'))
          OR (a.action = 'routed'
           AND COALESCE(a.details->>'to_status', '') IN ('agent_review', 'in_review', 'merged', 'approved', 'agent_accepted'))
        )
    )
    AND NOT EXISTS (
      SELECT 1
      FROM activity_log chained
      WHERE chained.issue_id = t.issue_id
        AND chained.action = 'chained_run_entered'
        AND chained.details->>'task_id' = t.id::text
        AND COALESCE(chained.details->>'step', '') NOT IN ('', 'agent_review', 'in_review', 'need_decision', 'merged', 'approved', 'agent_accepted', 'blocked')
    )
    AND NOT EXISTS (
      SELECT 1 FROM issue_pull_request l JOIN github_pull_request p ON p.id = l.pull_request_id
      WHERE l.issue_id = t.issue_id AND p.branch IS NOT NULL AND p.branch <> ''
        AND (right(p.branch, 12) = right(replace(t.id::text, '-', ''), 12)
             OR (t.branch_name = p.branch AND t.created_at <= p.pr_created_at)))
  )
ORDER BY t.created_at, t.id;

-- name: CopyWorkflowRoleToRetry :exec
-- A retry works the role its parent did: the newest workflow_role row of the
-- parent task is copied for the child, so a reviewer's retry stays a reviewer's.
INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
SELECT a.workspace_id, a.issue_id, a.actor_type, a.actor_id, 'workflow_role',
       jsonb_set(a.details, '{task_id}', to_jsonb(@child_task_id::text))
FROM activity_log a
WHERE a.issue_id = @issue_id AND a.action = 'workflow_role' AND a.details->>'task_id' = @parent_task_id::text
ORDER BY a.created_at DESC, a.id DESC
LIMIT 1;

-- name: GetLatestChainedRunRetryDetails :one
-- The newest chained_run_retry row of an issue: the retry a failed chained run
-- got (CHE-7675). pgx.ErrNoRows when the issue never had one.
SELECT details FROM activity_log
WHERE issue_id = $1 AND action = 'chained_run_retry'
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: HasChainedRunEntered :one
-- Whether the task carried the issue into the step itself (a chained move,
-- CHE-7675), as opposed to being dispatched straight into it.
SELECT EXISTS (
  SELECT 1 FROM activity_log
  WHERE issue_id = @issue_id AND action = 'chained_run_entered'
    AND details->>'task_id' = @task_id::text AND details->>'step' = @step::text
);

-- name: GetLatestIssueActivityByAction :one
-- The newest activity of one action on an issue, however old: a scan window
-- would miss a quick_entry row that a busy issue has long buried.
SELECT * FROM activity_log
WHERE issue_id = $1 AND action = $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListRecentSquadHandoffs :many
-- The newest squad handoff records on one issue, newest first. Served by
-- idx_activity_log_issue_keyset; the action filter is applied to that window.
SELECT * FROM activity_log
WHERE issue_id = @issue_id
  AND action = 'squad_handoff'
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: CountSquadMemberHandoffsSince :one
SELECT count(*) FROM activity_log
WHERE issue_id = @issue_id
  AND action = 'squad_handoff'
  AND details->>'kind' = 'member'
  AND created_at > @since;

-- name: CountOverdueRunSignals :one
SELECT count(*) FROM activity_log
WHERE issue_id = $1 AND action = 'overdue_run'
  AND created_at >= $2 AND created_at < $3;
