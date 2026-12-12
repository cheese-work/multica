-- =====================
-- PR auto-complete (MUL-7429)
-- =====================

-- name: GetIssuePRAutoCompleteDisabled :one
SELECT EXISTS (
    SELECT 1 FROM issue_pr_automation
    WHERE issue_id = $1 AND auto_complete_disabled
)::boolean AS disabled;

-- name: SetIssuePRAutoCompleteDisabled :exec
INSERT INTO issue_pr_automation (
    issue_id, workspace_id, auto_complete_disabled, updated_by_type, updated_by_id
) VALUES (
    $1, $2, $3, sqlc.narg('updated_by_type'), sqlc.narg('updated_by_id')
)
ON CONFLICT (issue_id) DO UPDATE SET
    auto_complete_disabled = EXCLUDED.auto_complete_disabled,
    updated_by_type = EXCLUDED.updated_by_type,
    updated_by_id = EXCLUDED.updated_by_id,
    updated_at = now();

-- name: IsPullRequestExcludedFromIssue :one
SELECT EXISTS (
    SELECT 1 FROM issue_pull_request_exclusion
    WHERE issue_id = $1 AND pull_request_id = $2
)::boolean AS excluded;

-- name: ExcludePullRequestFromIssue :exec
INSERT INTO issue_pull_request_exclusion (
    issue_id, pull_request_id, workspace_id, excluded_by_type, excluded_by_id
) VALUES (
    $1, $2, $3, sqlc.narg('excluded_by_type'), sqlc.narg('excluded_by_id')
)
ON CONFLICT (issue_id, pull_request_id) DO UPDATE SET
    excluded_by_type = EXCLUDED.excluded_by_type,
    excluded_by_id = EXCLUDED.excluded_by_id,
    created_at = now();

-- name: DeletePullRequestExclusion :exec
DELETE FROM issue_pull_request_exclusion
WHERE issue_id = $1 AND pull_request_id = $2;

-- name: ListIssueLinkedPullRequestStates :many
-- Delivery PRs across GitHub and self-hosted providers, for the merge decision.
-- GitHub reference links are excluded. Ordered by number so reasons read stably.
SELECT pr.id, 'github'::text AS provider, pr.pr_number, pr.state,
       pr.repo_owner, pr.repo_name, pr.merge_commit_sha
FROM github_pull_request pr
JOIN issue_pull_request ipr ON ipr.pull_request_id = pr.id
WHERE ipr.issue_id = $1 AND ipr.link_kind = 'closing'
UNION ALL
SELECT pr.id, pr.provider AS provider, pr.pr_number, pr.state,
       pr.repo_owner, pr.repo_name, ''::text AS merge_commit_sha
FROM vcs_pull_request pr
JOIN issue_vcs_pull_request ipr ON ipr.pull_request_id = pr.id
WHERE ipr.issue_id = $1
ORDER BY pr_number;

-- name: MoveIssueFromPullRequests :one
-- Conditional status write for the PR merge automation. It lands only if the
-- issue is still in the status the decision saw (two merges racing move it
-- once), is not already in the target, and the linked PRs still have a merged PR
-- and none open or draft when the write runs (a PR linked between the decision and
-- this statement keeps the issue where it is; a closed-unmerged PR, such as a
-- superseded draft, does not block). tree_checked skips that own-links guard: the
-- caller already applied the include_child_prs rule over the issue and its
-- children (CHE-5242). Repositions and clears a duplicate mark like
-- UpdateIssueStatus does; the target is never cancelled.
UPDATE issue AS i SET
    status = sqlc.arg('target_status')::text,
    duplicate_of_issue_id = NULL,
    position = (
        SELECT COALESCE(MIN(target.position), 0) - 1
        FROM issue AS target
        WHERE target.workspace_id = i.workspace_id
          AND target.status = sqlc.arg('target_status')::text
    ),
    revision = i.revision + 1,
    last_activity_at = GREATEST(COALESCE(i.last_activity_at, i.updated_at), now()),
    updated_at = now()
WHERE i.id = $1
  AND i.workspace_id = $2
  AND i.status = sqlc.arg('expected_status')::text
  AND i.status <> sqlc.arg('target_status')::text
  AND (
      sqlc.arg('tree_checked')::bool
      OR (
      EXISTS (
          SELECT 1 FROM issue_pull_request ipr
          JOIN github_pull_request pr ON pr.id = ipr.pull_request_id
          WHERE ipr.issue_id = i.id AND ipr.link_kind = 'closing' AND pr.state = 'merged'
          UNION ALL
          SELECT 1 FROM issue_vcs_pull_request ipr
          JOIN vcs_pull_request pr ON pr.id = ipr.pull_request_id
          WHERE ipr.issue_id = i.id AND pr.state = 'merged'
      )
      AND NOT EXISTS (
          SELECT 1 FROM issue_pull_request ipr
          JOIN github_pull_request pr ON pr.id = ipr.pull_request_id
          WHERE ipr.issue_id = i.id AND ipr.link_kind = 'closing' AND pr.state NOT IN ('merged', 'closed')
      )
      AND NOT EXISTS (
          SELECT 1 FROM issue_vcs_pull_request ipr
          JOIN vcs_pull_request pr ON pr.id = ipr.pull_request_id
          WHERE ipr.issue_id = i.id AND pr.state NOT IN ('merged', 'closed')
      )
      )
  )
RETURNING i.*;

-- name: IssuePullRequestsAllMerged :one
-- The guard of MoveIssueFromPullRequests as a read, for the workflow handoff
-- write: at least one delivery PR is merged and none is open or draft. A
-- closed-unmerged PR does not block.
SELECT (
    EXISTS (
        SELECT 1 FROM issue_pull_request ipr
        JOIN github_pull_request pr ON pr.id = ipr.pull_request_id
        WHERE ipr.issue_id = $1 AND ipr.link_kind = 'closing' AND pr.state = 'merged'
        UNION ALL
        SELECT 1 FROM issue_vcs_pull_request ipr
        JOIN vcs_pull_request pr ON pr.id = ipr.pull_request_id
        WHERE ipr.issue_id = $1 AND pr.state = 'merged'
    )
    AND NOT EXISTS (
        SELECT 1 FROM issue_pull_request ipr
        JOIN github_pull_request pr ON pr.id = ipr.pull_request_id
        WHERE ipr.issue_id = $1 AND ipr.link_kind = 'closing' AND pr.state NOT IN ('merged', 'closed')
    )
    AND NOT EXISTS (
        SELECT 1 FROM issue_vcs_pull_request ipr
        JOIN vcs_pull_request pr ON pr.id = ipr.pull_request_id
        WHERE ipr.issue_id = $1 AND pr.state NOT IN ('merged', 'closed')
    )
)::bool AS all_merged;
