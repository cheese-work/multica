-- name: ScheduleGitHubRateLimitResume :one
-- One pending row per issue: a repeat report keeps the later wake time.
INSERT INTO github_rate_limit_resume (workspace_id, issue_id, task_id, reset_at, wake_at)
VALUES (@workspace_id, @issue_id, @task_id, @reset_at, @wake_at)
ON CONFLICT (issue_id) WHERE settled_at IS NULL DO UPDATE
SET task_id = EXCLUDED.task_id,
    reset_at = GREATEST(github_rate_limit_resume.reset_at, EXCLUDED.reset_at),
    wake_at = GREATEST(github_rate_limit_resume.wake_at, EXCLUDED.wake_at)
RETURNING *;

-- name: GetPendingGitHubRateLimitResume :one
SELECT * FROM github_rate_limit_resume WHERE issue_id = @issue_id AND settled_at IS NULL;

-- name: ListPendingGitHubRateLimitResumes :many
SELECT r.issue_id, r.reset_at, r.wake_at FROM github_rate_limit_resume r
JOIN issue i ON i.id = r.issue_id
WHERE r.workspace_id = @workspace_id AND r.settled_at IS NULL
  AND (sqlc.narg('hidden_project_ids')::uuid[] IS NULL OR NOT (COALESCE(i.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY(sqlc.narg('hidden_project_ids')::uuid[])));

-- name: ClaimDueGitHubRateLimitResumes :many
-- Due rows whose issue has no live run: a run still going will see the reset on
-- its own, and the row stays pending until it ends.
UPDATE github_rate_limit_resume r
SET settled_at = now(), outcome = 'claimed'
WHERE r.id IN (
    SELECT c.id FROM github_rate_limit_resume c
    WHERE c.settled_at IS NULL AND c.wake_at <= @now
      AND NOT EXISTS (SELECT 1 FROM agent_task_queue t WHERE t.issue_id = c.issue_id
                      AND t.status IN ('queued', 'dispatched', 'running'))
    ORDER BY c.wake_at ASC
    LIMIT @page_limit
    FOR UPDATE SKIP LOCKED
)
RETURNING r.*;

-- name: SettleGitHubRateLimitResume :exec
UPDATE github_rate_limit_resume SET outcome = @outcome, resume_task_id = @resume_task_id WHERE id = @id;

-- name: ExpireStaleGitHubRateLimitResumes :execrows
-- A row whose issue never went idle is dropped: the run that held it was the
-- retry the limit was waiting for.
UPDATE github_rate_limit_resume SET settled_at = now(), outcome = 'expired'
WHERE settled_at IS NULL AND wake_at < @cutoff;

-- name: GitHubRateLimitResumeEligible :one
-- The issue is still the agent's open work: in progress or parked blocked by the
-- agent, never held, decision-waiting, dependency-blocked or in a paused project.
SELECT EXISTS (
    SELECT 1 FROM issue i
    WHERE i.id = @issue_id
      AND i.status IN ('in_progress', 'blocked')
      AND i.assignee_type = 'agent'
      AND i.assignee_id IS NOT NULL
      AND (i.project_id IS NULL OR NOT EXISTS (
            SELECT 1 FROM project p WHERE p.id = i.project_id AND p.status = 'paused'))
      AND ltrim(split_part(COALESCE(i.description, ''), E'\n', 1)) NOT LIKE @stop_prefix::text
      AND NOT EXISTS (
            SELECT 1 FROM issue par WHERE par.id = i.parent_issue_id
              AND (COALESCE(par.metadata->>'delivery_stop', '') = 'stopped'
                   OR COALESCE(par.metadata->'delivery_stop'->>'state', '') = 'stopped'))
      AND COALESCE(i.metadata->>'delivery_stop', '') <> 'stopped'
      AND COALESCE(i.metadata->'delivery_stop'->>'state', '') <> 'stopped'
      AND NOT EXISTS (SELECT 1 FROM decision_request d WHERE d.issue_id = i.id AND d.status = 'open')
      AND NOT issue_has_open_blockers(i.workspace_id, i.id)
);
