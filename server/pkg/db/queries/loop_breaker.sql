-- name: CountAgentIssueRunsSince :one
-- Runs an agent started on one issue since a cutoff (CHE-5135 loop breaker).
-- A run cancelled before it started is not a run.
SELECT count(*)::bigint FROM agent_task_queue
WHERE issue_id = $1 AND agent_id = $2 AND created_at > $3
  AND (status <> 'cancelled' OR started_at IS NOT NULL);

-- name: CountIssueBlockedCyclesSince :one
-- in_progress -> blocked moves of one issue since a cutoff, counted only after
-- the newest PR head change and the newest link of a PR with a known head
-- (CHE-12369): a new head resets the count, and cycles before the PR was linked
-- never count against it, so a legitimate correction cycle is never part of a
-- ping-pong. An issue with no linked PR head has nothing to hold unchanged and
-- counts zero.
SELECT count(*)::bigint FROM activity_log a
WHERE a.issue_id = sqlc.arg('issue_id')::uuid
  AND a.action = 'status_changed'
  AND a.details->>'from' = 'in_progress'
  AND a.details->>'to' = 'blocked'
  AND a.created_at > GREATEST(
      sqlc.arg('since')::timestamptz,
      COALESCE((SELECT max(e.created_at) FROM issue_pr_event e WHERE e.issue_id = a.issue_id AND e.kind = 'head_changed'), '-infinity'::timestamptz),
      COALESCE((SELECT max(ip.linked_at) FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id WHERE ip.issue_id = a.issue_id AND COALESCE(p.head_sha, '') <> ''), '-infinity'::timestamptz)
  )
  AND EXISTS (SELECT 1 FROM issue_pull_request ip JOIN github_pull_request p ON p.id = ip.pull_request_id WHERE ip.issue_id = a.issue_id AND COALESCE(p.head_sha, '') <> '');

-- name: ListAgentIssueRunTriggersSince :many
-- The trigger type of an agent's most recent runs on one issue since a cutoff,
-- newest first, for the loop breaker's alert.
SELECT COALESCE(
    NULLIF(trigger_evidence_kind, ''),
    CASE WHEN trigger_comment_id IS NOT NULL THEN 'comment'
         WHEN autopilot_run_id IS NOT NULL THEN 'autopilot_run'
         ELSE 'unknown' END
)::text AS trigger_type
FROM agent_task_queue
WHERE issue_id = $1 AND agent_id = $2 AND created_at > $3
  AND (status <> 'cancelled' OR started_at IS NOT NULL)
ORDER BY created_at DESC, id DESC
LIMIT $4;

-- name: ClaimLoopBreakerNotice :one
-- Claims the loop-breaker alert for one (issue, agent): none if one was claimed
-- within the last hour. A lost race returns pgx.ErrNoRows, so only the claiming
-- caller posts the comment. window_id is "<agent id>:<claim time>".
INSERT INTO run_budget_notice (id, workspace_id, issue_id, window_id, kind)
SELECT $1, $2, $3, $4::text, 'loop_breaker'
WHERE NOT EXISTS (
    SELECT 1 FROM run_budget_notice
    WHERE issue_id = $3 AND kind = 'loop_breaker'
      AND window_id LIKE $5::text AND created_at > now() - interval '1 hour'
)
ON CONFLICT (issue_id, window_id, kind) DO NOTHING
RETURNING id;
