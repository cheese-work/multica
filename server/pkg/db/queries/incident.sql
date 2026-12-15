-- name: ListIncidentWorkspaces :many
-- CHE-9892: workspaces that turned on settings.incident_response (shadow or act).
SELECT id, settings FROM workspace
WHERE settings -> 'incident_response' ->> 'mode' IN ('shadow', 'act');

-- name: ListIncidentFailedRuns :many
-- Failed runs of one workspace in the last window_seconds. The caller classifies the error.
SELECT t.id, t.issue_id, t.agent_id, t.completed_at, t.error
FROM agent_task_queue t
JOIN issue i ON i.id = t.issue_id
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND t.status = 'failed'
  AND t.error IS NOT NULL
  AND t.completed_at > now() - make_interval(secs => sqlc.arg('window_seconds')::float8)
ORDER BY t.completed_at;

-- name: ListOpenIncidentIssues :many
-- One open incident issue per error class: the class and the newest failure it reports live in metadata.
SELECT i.id, (i.metadata ->> 'incident_class')::text AS class, COALESCE(i.metadata ->> 'incident_last_failure_at', '')::text AS last_failure_at,
       i.created_at, i.metadata
FROM issue i
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND i.metadata ->> 'incident_class' IS NOT NULL
  AND i.status NOT IN ('done', 'cancelled')
  AND NOT EXISTS (
    SELECT 1 FROM issue_status s
    WHERE s.workspace_id = i.workspace_id AND s.key = i.status AND s.category IN ('done', 'closed'))
ORDER BY i.created_at;

-- name: GetIncidentDMSession :one
-- The member's newest active DM created in the product (channel-bridged chats are out).
SELECT cs.id, cs.agent_id FROM chat_session cs
WHERE cs.workspace_id = sqlc.arg('workspace_id')
  AND cs.creator_id = sqlc.arg('creator_id')
  AND cs.status = 'active'
  AND cs.channel_origin_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM channel_chat_session_binding b WHERE b.chat_session_id = cs.id)
ORDER BY cs.updated_at DESC
LIMIT 1;

-- name: ListIncidentPendingDMs :many
-- Incident issues whose one DM has not been delivered yet: the text waits in metadata until the member has an active DM.
SELECT id, (metadata ->> 'incident_dm_text')::text AS dm_text
FROM issue
WHERE workspace_id = sqlc.arg('workspace_id')
  AND metadata ->> 'incident_dm_text' IS NOT NULL
ORDER BY created_at;

-- name: ListIncidentFailedRunsSince :many
-- CHE-10030: failed runs of one workspace since a time. An open incident reads its own history, which is
-- older than the sweep window once the incident has lasted a while. The caller classifies the error.
-- The provider and model are the ones recorded on the run: the runtime that ran it and the model the daemon applied.
-- A run that failed before the daemon reported its launch has no applied model; the model the claim handed the
-- daemon (claimed_model, written at claim and never from the agent's current settings) names its lane instead.
-- A run that failed before any claim records neither.
SELECT t.id, t.issue_id, t.agent_id, t.completed_at, t.error,
       COALESCE(r.provider, '')::text AS provider, COALESCE(NULLIF(t.applied_model, ''), t.claimed_model, '')::text AS model
FROM agent_task_queue t
JOIN issue i ON i.id = t.issue_id
LEFT JOIN agent_runtime r ON r.id = t.runtime_id
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND t.status = 'failed'
  AND t.error IS NOT NULL
  AND t.completed_at >= sqlc.arg('since')::timestamptz
ORDER BY t.completed_at;

-- name: ListIncidentAgents :many
-- CHE-10030: every live agent of a workspace with what a reroute needs: model and runtime provider for the
-- lab, runtime status, owner and invocation mode, free-slot inputs (queued, dispatched and running runs)
-- and the names of the enabled skills.
SELECT a.id, a.owner_id, a.permission_mode, a.max_concurrent_tasks,
       COALESCE(a.model, '')::text AS model,
       COALESCE(r.provider, '')::text AS provider,
       COALESCE(r.status, '')::text AS runtime_status,
       (a.scheduling_paused_at IS NOT NULL)::bool AS paused,
       (SELECT count(*) FROM agent_task_queue t
         WHERE t.agent_id = a.id AND t.status IN ('queued', 'dispatched', 'running'))::int AS busy_runs,
       COALESCE((SELECT array_agg(s.name ORDER BY s.name)
                   FROM agent_skill ags JOIN skill s ON s.id = ags.skill_id
                  WHERE ags.agent_id = a.id AND ags.enabled), '{}')::text[] AS skills
FROM agent a
LEFT JOIN agent_runtime r ON r.id = a.runtime_id
WHERE a.workspace_id = sqlc.arg('workspace_id')
  AND a.archived_at IS NULL
  AND a.kind = 'user';

-- name: ListIncidentWork :many
-- CHE-10030: open issues assigned to an affected agent whose newest run of that agent is queued or failed.
-- A run that is dispatched, running, deferred (a native provider hold or backoff) or waiting is owned by another
-- path and is not listed. The caller keeps a failed run only when its error is of the incident class.
SELECT i.id AS issue_id, i.status, i.assignee_id,
       lt.id AS task_id, lt.status AS task_status, COALESCE(lt.error, '')::text AS task_error,
       lt.completed_at, COALESCE(lt.workflow_step, '')::text AS workflow_step
FROM issue i
JOIN LATERAL (
  SELECT t.id, t.status, t.error, t.completed_at, t.workflow_step
  FROM agent_task_queue t
  WHERE t.issue_id = i.id AND t.agent_id = i.assignee_id
  ORDER BY t.created_at DESC
  LIMIT 1
) lt ON true
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND i.assignee_type = 'agent'
  AND i.assignee_id = ANY(sqlc.arg('agent_ids')::uuid[])
  AND lt.status IN ('queued', 'failed')
  AND NOT EXISTS (
    SELECT 1 FROM issue_status s
    WHERE s.workspace_id = i.workspace_id AND s.key = i.status AND s.category IN ('done', 'closed'))
  AND i.status NOT IN ('done', 'cancelled')
ORDER BY i.created_at;

-- name: ListIncidentRetryState :many
-- CHE-10030: the state of the issue behind each failed run, read when the incident closes.
SELECT t.id AS run_id, i.id AS issue_id, t.agent_id,
       (i.status NOT IN ('done', 'cancelled') AND NOT EXISTS (
          SELECT 1 FROM issue_status s
          WHERE s.workspace_id = i.workspace_id AND s.key = i.status AND s.category IN ('done', 'closed')))::bool AS issue_open,
       COALESCE(i.assignee_type = 'agent' AND i.assignee_id = t.agent_id, false)::bool AS still_assigned,
       NOT EXISTS (
         SELECT 1 FROM agent_task_queue n
         WHERE n.issue_id = t.issue_id AND n.agent_id = t.agent_id AND n.id <> t.id AND n.created_at > t.created_at) AS is_latest,
       EXISTS (
         SELECT 1 FROM agent_task_queue n
         WHERE n.issue_id = t.issue_id AND n.agent_id = t.agent_id
           AND n.status IN ('queued', 'deferred', 'dispatched', 'running', 'waiting_local_directory')) AS busy
FROM agent_task_queue t
JOIN issue i ON i.id = t.issue_id
WHERE i.workspace_id = sqlc.arg('workspace_id')
  AND t.id = ANY(sqlc.arg('run_ids')::uuid[]);

-- name: ListIncidentSuccesses :many
-- CHE-10030: the newest completed model run per agent, provider and model since a time. The provider and model
-- are the ones recorded on the run, not the agent's current settings. A recovery is a success on the same
-- provider and model as the failed run, and for quota and auth failures by the same agent.
SELECT t.agent_id, COALESCE(r.provider, '')::text AS provider, t.applied_model::text AS model,
       max(t.completed_at)::timestamptz AS last_success_at
FROM agent_task_queue t
JOIN agent a ON a.id = t.agent_id
LEFT JOIN agent_runtime r ON r.id = t.runtime_id
WHERE a.workspace_id = sqlc.arg('workspace_id')
  AND t.status = 'completed'
  -- A run that applied a model: a script autopilot completes without calling one, so it proves no recovery.
  AND COALESCE(t.applied_model, '') <> ''
  AND t.completed_at >= sqlc.arg('since')::timestamptz
GROUP BY t.agent_id, r.provider, t.applied_model;

-- name: CountIncidentMove :exec
-- CHE-10030: one more issue moved by the incident. It runs inside the move's own transaction, so a move and its
-- count commit or roll back together. The counter is a number (issue metadata holds primitive values only).
UPDATE issue SET metadata = metadata || jsonb_build_object('incident_moved', COALESCE((metadata ->> 'incident_moved')::int, 0) + 1)
WHERE id = @incident_id;
