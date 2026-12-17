-- =====================
-- GitHub API snapshot (MUL-5265, Plan C)
--
-- These queries back the API-snapshot refresh pipeline. The GitHub GraphQL
-- response is the single source of truth; each successful fetch is written as
-- one atomic batch replace (guarded update of the PR row + full replace of the
-- per-check rows) inside a single transaction.
-- =====================

-- name: ListGitHubPRRowsByAddress :many
-- One (installation, owner, repo, number) address can map to several
-- github_pull_request rows — the same installation can be bound to multiple
-- workspaces (#4823/#4855), each mirroring its own row. A single API fetch is
-- applied to every matching row (each guarded by its own head_sha).
--
-- CHE-374 review round 4, item 2: row selection is filtered to workspaces that
-- have not explicitly turned GitHub off (`settings->>'github_enabled' =
-- 'false'`), matching githubEnabledForWorkspace's "absent/unparseable =
-- enabled, only explicit false disables" semantics. The manager calls this
-- once BEFORE the outbound fetch (an empty result skips the fetch entirely)
-- and again AFTER the fetch to select rows to write, so a workspace whose
-- flag flips to disabled between those two calls is still excluded from the
-- write — the row selection step is the single place both checks share.
SELECT gpr.id, gpr.workspace_id, gpr.head_sha, gpr.state
FROM github_pull_request gpr
JOIN workspace w ON w.id = gpr.workspace_id
WHERE gpr.installation_id = $1
  AND gpr.repo_owner = $2
  AND gpr.repo_name = $3
  AND gpr.pr_number = $4
  AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false';

-- name: HasGitHubPRSnapshotConsumer :one
-- Gate for the event-driven snapshot triggers (pull_request webhook and CI
-- events). A snapshot is only worth an installation API call when something
-- reads it: a PR linked to at least one issue renders a snapshot card, and a
-- PR watched by an active chat "checks finished" wakeup is matched by address
-- without any issue link (same matching as watched_chat_prs in
-- ListStaleChecksWatchedGitHubPRs). The same address can map to several
-- per-workspace rows; a consumer in any of them justifies the single
-- address-scoped fetch.
SELECT (
    EXISTS (
        SELECT 1
        FROM github_pull_request AS pr
        JOIN issue_pull_request AS ipr ON ipr.pull_request_id = pr.id
        WHERE pr.installation_id = sqlc.arg('installation_id')
          AND pr.repo_owner = sqlc.arg('repo_owner')
          AND pr.repo_name = sqlc.arg('repo_name')
          AND pr.pr_number = sqlc.arg('pr_number')
    )
    OR EXISTS (
        SELECT 1
        FROM github_pull_request AS pr
        JOIN chat_wakeup AS cw
          ON cw.workspace_id = pr.workspace_id
         AND lower(pr.repo_owner) = lower(split_part(cw.condition->>'repo', '/', 1))
         AND lower(pr.repo_name) = lower(split_part(cw.condition->>'repo', '/', 2))
         AND pr.pr_number = CASE
             WHEN COALESCE(cw.condition->>'number', '') ~ '^[0-9]{1,9}$' THEN (cw.condition->>'number')::INTEGER
         END
        WHERE pr.installation_id = sqlc.arg('installation_id')
          AND pr.repo_owner = sqlc.arg('repo_owner')
          AND pr.repo_name = sqlc.arg('repo_name')
          AND pr.pr_number = sqlc.arg('pr_number')
          AND cw.status = 'active'
          AND cw.kind = 'condition'
          AND cw.condition->>'type' = 'pull_request'
          AND cw.condition->>'event' = 'checks_finished'
    )
)::boolean AS has_consumer;

-- name: UpdateGitHubPRSnapshot :execrows
-- Head-SHA anti-stale write (acceptance criterion 1): the snapshot is written
-- only when the row's current head_sha still equals the head the snapshot was
-- fetched for. If the head advanced (a newer push landed while this request was
-- in flight, mirrored by the pull_request webhook), 0 rows are updated and the
-- caller discards the whole response — the per-check replace is skipped too.
--
-- CHE-374 review round 5, item 2: the write also re-checks the workspace's
-- current github_enabled state, not just the head_sha. Manager.process
-- re-selects eligible rows once before this per-row loop (closing the
-- fetch-vs-write flip race), but a workspace can still flip to disabled
-- between that re-select and this specific row's write. Selection filters
-- eligibility; without this predicate the write did not. Uses the same
-- `IS DISTINCT FROM 'false'` form as ListGitHubPRRowsByAddress /
-- ListStaleUndecidedGitHubPRs (absent/unparseable = enabled, only explicit
-- false disables) so selection and write semantics stay identical.
UPDATE github_pull_request AS gpr
SET api_mergeable          = sqlc.narg('api_mergeable'),
    api_merge_state_status = sqlc.narg('api_merge_state_status'),
    checks_rollup_state    = sqlc.narg('checks_rollup_state'),
    snapshot_head_sha      = sqlc.arg('head_sha'),
    snapshot_base_ref      = sqlc.narg('base_ref'),
    snapshot_fetched_at    = sqlc.arg('fetched_at'),
    updated_at             = now()
WHERE gpr.id = sqlc.arg('pr_id')
  AND gpr.head_sha = sqlc.arg('head_sha')
  AND EXISTS (
      SELECT 1 FROM workspace w
      WHERE w.id = gpr.workspace_id
        AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false'
  );

-- name: ListGitHubPRRedCheckNames :many
-- Names of the checks stored red or flaky for this head, read before the
-- per-check replace so a green rerun of the same head can be marked flaky.
SELECT name FROM github_pull_request_check_run
WHERE pr_id = $1 AND head_sha = $2 AND red_cause IN ('pr', 'infra', 'flaky');

-- name: DeleteGitHubPRCheckRuns :exec
-- First half of the atomic per-check replace. Runs inside the same transaction
-- as UpdateGitHubPRSnapshot and the inserts below.
DELETE FROM github_pull_request_check_run WHERE pr_id = $1;

-- name: InsertGitHubPRCheckRun :exec
INSERT INTO github_pull_request_check_run (
    pr_id, head_sha, ordinal, name, status, conclusion, details_url, is_status_context, red_cause, app_id
) VALUES (
    $1, $2, $3, $4, $5, sqlc.narg('conclusion'), sqlc.narg('details_url'), $6, sqlc.narg('red_cause'), sqlc.narg('app_id')
);

-- name: ListStaleUndecidedGitHubPRs :many
-- TTL / safety-net sweep source. Returns distinct addresses of issue-linked
-- open/draft PRs whose snapshot is missing for the current head (never
-- fetched or head_sha advanced past snapshot_head_sha) or both stale and
-- undecided. A decided snapshot for the current head leaves the periodic
-- refresh set; later webhook, watched-wakeup, or view activity can still
-- refresh it. Unlinked PRs watched by an active chat wakeup are swept by
-- ListStaleChecksWatchedGitHubPRs on its tighter TTL instead.
-- The caller advances an address cursor after each bounded batch. Rows after
-- the cursor sort first, followed by a wrap to the start, so even perpetually
-- failing addresses cannot pin the same first LIMIT rows forever.
-- Keep the enabled-workspace filter here so disabled workspaces do not enqueue
-- sweep work; Manager.process repeats its row-selection check before fetching.
-- MATERIALIZED limits the snapshot and check-run probes to linked open/draft
-- rows, which avoids scanning every pull request (MUL-11199).
WITH linked_open AS MATERIALIZED (
    SELECT pr.id, pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number,
           pr.workspace_id, pr.head_sha, pr.snapshot_head_sha,
           pr.snapshot_fetched_at, pr.api_mergeable, pr.checks_rollup_state
    FROM github_pull_request AS pr
    WHERE pr.state IN ('open', 'draft')
      AND EXISTS (
          SELECT 1
          FROM issue_pull_request AS ipr
          WHERE ipr.pull_request_id = pr.id
      )
      AND EXISTS (
          SELECT 1
          FROM workspace AS w
          WHERE w.id = pr.workspace_id
            AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false'
      )
), candidates AS (
    SELECT pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number
    FROM linked_open AS pr
    WHERE (
          pr.snapshot_fetched_at IS NULL
          OR (pr.head_sha <> '' AND pr.snapshot_head_sha <> pr.head_sha)
          OR pr.snapshot_fetched_at < sqlc.arg('older_than')
      )
      AND (
          pr.snapshot_fetched_at IS NULL
          OR (pr.head_sha <> '' AND pr.snapshot_head_sha <> pr.head_sha)
          OR pr.api_mergeable IS NULL
          OR pr.api_mergeable = 'UNKNOWN'
          OR pr.checks_rollup_state IN ('PENDING', 'EXPECTED')
          OR EXISTS (
              SELECT 1
              FROM github_pull_request_check_run AS cr
              WHERE cr.pr_id = pr.id AND cr.status <> 'completed'
          )
      )
    GROUP BY pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number
)
SELECT installation_id, repo_owner, repo_name, pr_number
FROM candidates
ORDER BY (
    ROW(installation_id, repo_owner, repo_name, pr_number) >
    ROW(
        sqlc.arg('after_installation_id')::BIGINT,
        sqlc.arg('after_repo_owner')::TEXT,
        sqlc.arg('after_repo_name')::TEXT,
        sqlc.arg('after_pr_number')::INTEGER
    )
) DESC,
installation_id, repo_owner, repo_name, pr_number
LIMIT sqlc.arg('max_rows');

-- name: ClaimGitHubPRsDueForRecheck :many
-- CHE-1665: slow re-check of open/draft PRs whose snapshot, decided or not, is
-- older than the re-check TTL. A base moved by a direct push sends no
-- pull_request event, so a decided MERGEABLE snapshot can turn DIRTY unseen;
-- this sweep is what notices. A PR is due when both its last snapshot and its
-- last pick (snapshot_recheck_at) are older than the TTL. Picking stamps
-- snapshot_recheck_at, so a PR whose fetch fails waits one TTL before it is
-- picked again and cannot hold the per-installation or global cap. Least
-- recently touched first, at most per_installation addresses per installation
-- per batch, so one busy installation cannot starve the rest.
WITH candidates AS (
    SELECT pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number,
           MIN(GREATEST(pr.snapshot_fetched_at, pr.snapshot_recheck_at))::TIMESTAMPTZ AS last_touched_at,
           MIN(pr.snapshot_fetched_at)::TIMESTAMPTZ AS oldest_fetched_at
    FROM github_pull_request AS pr
    WHERE pr.state IN ('open', 'draft')
      AND pr.snapshot_fetched_at < sqlc.arg('older_than')
      AND (pr.snapshot_recheck_at IS NULL OR pr.snapshot_recheck_at < sqlc.arg('older_than'))
      AND EXISTS (
          SELECT 1
          FROM workspace w
          WHERE w.id = pr.workspace_id
            AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false'
      )
    GROUP BY pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number
), ranked AS (
    SELECT c.*, ROW_NUMBER() OVER (
        PARTITION BY c.installation_id
        ORDER BY c.last_touched_at, c.repo_owner, c.repo_name, c.pr_number
    ) AS installation_rank
    FROM candidates AS c
), picked AS (
    SELECT r.installation_id, r.repo_owner, r.repo_name, r.pr_number, r.last_touched_at, r.oldest_fetched_at, r.installation_rank
    FROM ranked AS r
    WHERE r.installation_rank <= sqlc.arg('per_installation')::BIGINT
    ORDER BY r.installation_rank, r.last_touched_at
    LIMIT sqlc.arg('max_rows')
), stamped AS (
    UPDATE github_pull_request AS pr
    SET snapshot_recheck_at = sqlc.arg('picked_at')
    FROM picked AS p
    WHERE pr.installation_id = p.installation_id
      AND pr.repo_owner = p.repo_owner
      AND pr.repo_name = p.repo_name
      AND pr.pr_number = p.pr_number
      AND pr.state IN ('open', 'draft')
    RETURNING pr.id
)
SELECT installation_id, repo_owner, repo_name, pr_number, oldest_fetched_at
FROM picked
ORDER BY installation_rank, last_touched_at;
-- name: ListStaleConflictWatchedGitHubPRs :many
-- Second sweep source: open/draft PRs linked to any issue (CHE-6111: the
-- built-in pr_needs_attention wake needs a fresh snapshot, so no per-issue
-- "wake on merge conflict" rule is required). A decided snapshot leaves the undecided sweep,
-- but a base-branch move can turn it conflicting without any event for this
-- PR, so watched PRs are re-fetched on the TTL regardless. The batch is
-- bounded by max_rows. Like the undecided
-- sweep, an address cursor rotates the bounded batch, so addresses whose
-- fetches keep failing (their snapshot never gets newer) cannot pin it.
-- The issue_wakeup predicate must stay identical to the partial index
-- idx_issue_wakeup_pr_conflicts_issue (migration 820).
WITH candidates AS (
    SELECT pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number
    FROM github_pull_request AS pr
    WHERE pr.state IN ('open', 'draft')
      AND (
          pr.snapshot_fetched_at IS NULL
          OR (pr.head_sha <> '' AND pr.snapshot_head_sha <> pr.head_sha)
          OR pr.snapshot_fetched_at < sqlc.arg('older_than')
      )
      AND pr.id IN (SELECT ipr.pull_request_id FROM issue_pull_request AS ipr)
      AND EXISTS (
          SELECT 1
          FROM workspace w
          WHERE w.id = pr.workspace_id
            AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false'
      )
    GROUP BY pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number
)
SELECT installation_id, repo_owner, repo_name, pr_number
FROM candidates
ORDER BY (
    ROW(installation_id, repo_owner, repo_name, pr_number) >
    ROW(
        sqlc.arg('after_installation_id')::BIGINT,
        sqlc.arg('after_repo_owner')::TEXT,
        sqlc.arg('after_repo_name')::TEXT,
        sqlc.arg('after_pr_number')::INTEGER
    )
) DESC,
installation_id, repo_owner, repo_name, pr_number
LIMIT sqlc.arg('max_rows');

-- name: ListStaleChecksWatchedGitHubPRs :many
-- Third sweep source: open/draft PRs watched by an enabled "checks finished"
-- wakeup (issue or chat). A PR can leave the undecided sweep while a checks
-- wakeup is still waiting (for example, an initial fetch right after
-- synchronize saw no checks yet, or jobs were re-run on the same head), or
-- webhook/chase refreshes may have been dropped during a rate limit or deploy.
-- Sweeping watched PRs on a shorter TTL keeps --until-pr checks responsive
-- without relying on a manual page visit. Rotates an address cursor like the
-- other sweeps.
WITH watched_prs AS (
    SELECT ipr.pull_request_id AS pr_id
    FROM issue_wakeup AS w
    JOIN issue_pull_request AS ipr ON ipr.issue_id = w.issue_id
    WHERE w.enabled
      AND w.condition->>'type' = 'pull_request'
      AND w.condition->>'event' = 'checks_finished'
    UNION
    SELECT pr.id AS pr_id
    FROM chat_wakeup AS cw
    JOIN github_pull_request AS pr
      ON pr.workspace_id = cw.workspace_id
     AND lower(pr.repo_owner) = lower(split_part(cw.condition->>'repo', '/', 1))
     AND lower(pr.repo_name) = lower(split_part(cw.condition->>'repo', '/', 2))
     AND pr.pr_number = CASE
         WHEN COALESCE(cw.condition->>'number', '') ~ '^[0-9]{1,9}$' THEN (cw.condition->>'number')::INTEGER
     END
    WHERE cw.status = 'active'
      AND cw.kind = 'condition'
      AND cw.condition->>'type' = 'pull_request'
      AND cw.condition->>'event' = 'checks_finished'
),
candidates AS (
    SELECT pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number
    FROM watched_prs AS wp
    JOIN github_pull_request AS pr ON pr.id = wp.pr_id
    WHERE pr.state IN ('open', 'draft')
      AND (
          pr.snapshot_fetched_at IS NULL
          OR (pr.head_sha <> '' AND pr.snapshot_head_sha <> pr.head_sha)
          OR pr.snapshot_fetched_at < sqlc.arg('older_than')
      )
      AND EXISTS (
          SELECT 1
          FROM workspace w
          WHERE w.id = pr.workspace_id
            AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false'
      )
    GROUP BY pr.installation_id, pr.repo_owner, pr.repo_name, pr.pr_number
)
SELECT installation_id, repo_owner, repo_name, pr_number
FROM candidates
ORDER BY (
    ROW(installation_id, repo_owner, repo_name, pr_number) >
    ROW(
        sqlc.arg('after_installation_id')::BIGINT,
        sqlc.arg('after_repo_owner')::TEXT,
        sqlc.arg('after_repo_name')::TEXT,
        sqlc.arg('after_pr_number')::INTEGER
    )
) DESC,
installation_id, repo_owner, repo_name, pr_number
LIMIT sqlc.arg('max_rows');

-- name: ListChecksWatchedGitHubPRNumbers :many
-- Returns the subset of pr_numbers in one repository that are currently watched
-- by an enabled "checks finished" wakeup (issue or chat), so CI completion
-- webhooks can prioritize and refresh them even while installation background
-- sweeps are rate-limit paused.
WITH watched_prs AS (
    SELECT ipr.pull_request_id AS pr_id
    FROM issue_wakeup AS w
    JOIN issue_pull_request AS ipr ON ipr.issue_id = w.issue_id
    WHERE w.enabled
      AND w.condition->>'type' = 'pull_request'
      AND w.condition->>'event' = 'checks_finished'
    UNION
    SELECT pr.id AS pr_id
    FROM chat_wakeup AS cw
    JOIN github_pull_request AS pr
      ON pr.workspace_id = cw.workspace_id
     AND lower(pr.repo_owner) = lower(split_part(cw.condition->>'repo', '/', 1))
     AND lower(pr.repo_name) = lower(split_part(cw.condition->>'repo', '/', 2))
     AND pr.pr_number = CASE
         WHEN COALESCE(cw.condition->>'number', '') ~ '^[0-9]{1,9}$' THEN (cw.condition->>'number')::INTEGER
     END
    WHERE cw.status = 'active'
      AND cw.kind = 'condition'
      AND cw.condition->>'type' = 'pull_request'
      AND cw.condition->>'event' = 'checks_finished'
)
SELECT DISTINCT pr.pr_number
FROM github_pull_request AS pr
JOIN watched_prs AS wp ON wp.pr_id = pr.id
WHERE pr.installation_id = $1
  AND pr.repo_owner = $2
  AND pr.repo_name = $3
  AND pr.pr_number = ANY(sqlc.arg('pr_numbers')::INTEGER[])
  AND pr.state <> 'closed'
  AND EXISTS (
      SELECT 1
      FROM workspace w
      WHERE w.id = pr.workspace_id
        AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false'
  );

-- name: GetGitHubPRForRefresh :one
-- Looks up one mirrored PR by case-insensitive owner/repo and number so a
-- chat wakeup targeting a PR can kick off an immediate snapshot refresh.
SELECT installation_id, repo_owner, repo_name, pr_number, state, head_sha, snapshot_head_sha, snapshot_fetched_at
FROM github_pull_request
WHERE workspace_id = $1
  AND lower(repo_owner) = lower(sqlc.arg('repo_owner')::text)
  AND lower(repo_name) = lower(sqlc.arg('repo_name')::text)
  AND pr_number = $2
ORDER BY updated_at DESC
LIMIT 1;

-- name: ListConflictWatchedGitHubPRNumbersInRepo :many
-- Open/draft PRs in one repository linked to an issue (CHE-6111). A merge into
-- the repository can make them conflicting without an event of their own, so
-- the merge webhook re-fetches them. The partial issue_wakeup index is used by
-- the stale conflict-wakeup sweep, which still filters on enabled conflict rules.
SELECT DISTINCT pr.pr_number
FROM issue_pull_request AS ipr
JOIN github_pull_request AS pr ON pr.id = ipr.pull_request_id
WHERE pr.installation_id = $1 AND pr.repo_owner = $2 AND pr.repo_name = $3
  AND pr.state IN ('open', 'draft')
  AND pr.pr_number <> $4
ORDER BY pr.pr_number
LIMIT 200;

-- name: ListGitHubPRNumbersByHeadSHA :many
-- Resolves a commit SHA to the PR numbers whose head it is. `status` webhook
-- events (legacy commit statuses) carry a SHA + repo but no PR number, so we
-- map back through the mirrored head_sha to find which PR(s) to refresh.
SELECT DISTINCT pr_number
FROM github_pull_request
WHERE installation_id = $1 AND repo_owner = $2 AND repo_name = $3 AND head_sha = $4;

-- name: GetGitHubPullRequestByID :one
SELECT * FROM github_pull_request WHERE id = $1;

-- name: InvalidateOpenGitHubPRMergeStateOnBase :many
-- CHE-1417: a merge moves its base branch, which can make other open PRs on
-- that base DIRTY or BEHIND without any pull_request event of their own. Their
-- stored merge state no longer describes the base, so it is cleared (only on the
-- workspaces the caller passes, i.e. the allowlisted bindings): the
-- merge handler refreshes the returned PRs, and one the refresh queue drops is
-- undecided, so ListStaleUndecidedGitHubPRs picks it up. A row whose base is
-- not known yet (no snapshot since the column was added) is included.
-- CHE-2796: a stack child is based on the merged PR's head branch, which GitHub
-- retargets to the base when the parent merges, so it is included as well.
UPDATE github_pull_request
SET api_mergeable          = NULL,
    api_merge_state_status = NULL,
    updated_at             = now()
WHERE installation_id = sqlc.arg('installation_id')
  AND workspace_id = ANY(sqlc.arg('workspace_ids')::uuid[])
  AND repo_owner = sqlc.arg('repo_owner')
  AND repo_name = sqlc.arg('repo_name')
  AND state IN ('open', 'draft')
  AND pr_number <> sqlc.arg('merged_pr_number')
  AND (snapshot_base_ref = sqlc.arg('base_ref') OR snapshot_base_ref = sqlc.arg('head_ref') OR snapshot_base_ref IS NULL)
RETURNING id, workspace_id, installation_id, repo_owner, repo_name, pr_number;

-- name: InvalidateGitHubPRMergeState :exec
-- CHE-2796: a base-branch swap (pull_request.edited with changes.base) makes the
-- stored API merge verdict describe the old base, so it is cleared for the
-- caller's refresh to decide again. Workspaces that turned GitHub off are
-- skipped: the refresh pipeline excludes them, so a cleared row could never be
-- decided again.
UPDATE github_pull_request gpr
SET api_mergeable          = NULL,
    api_merge_state_status = NULL,
    updated_at             = now()
FROM workspace w
WHERE w.id = gpr.workspace_id
  AND (w.settings ->> 'github_enabled') IS DISTINCT FROM 'false'
  AND gpr.installation_id = sqlc.arg('installation_id')
  AND gpr.workspace_id = ANY(sqlc.arg('workspace_ids')::uuid[])
  AND gpr.repo_owner = sqlc.arg('repo_owner')
  AND gpr.repo_name = sqlc.arg('repo_name')
  AND gpr.pr_number = sqlc.arg('pr_number');

-- name: MarkGitHubPRClosedReplayPending :exec
-- CHE-3402: written before a closed-PR replay starts, so a failure after the
-- mirror row commits still leaves a retry marker.
INSERT INTO github_pr_closed_replay (installation_id, repo_owner, repo_name, pr_number)
VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING;

-- name: ClearGitHubPRClosedReplayPending :exec
DELETE FROM github_pr_closed_replay
WHERE installation_id = $1 AND repo_owner = $2 AND repo_name = $3 AND pr_number = $4;

-- name: ClaimGitHubPRClosedReplays :many
-- Least recently attempted first. Claiming stamps attempted_at, so replays that
-- keep failing rotate behind newer ones instead of pinning the batch.
UPDATE github_pr_closed_replay AS owed
SET attempted_at = now()
WHERE (owed.installation_id, owed.repo_owner, owed.repo_name, owed.pr_number) IN (
    SELECT c.installation_id, c.repo_owner, c.repo_name, c.pr_number
    FROM github_pr_closed_replay AS c
    ORDER BY c.attempted_at
    LIMIT $1
    FOR UPDATE SKIP LOCKED
)
RETURNING owed.installation_id, owed.repo_owner, owed.repo_name, owed.pr_number;

-- name: GitHubPRNeedsCommitIdentities :one
-- CHE-9319: true when the PR's workspace has the review_independence setting and
-- the stored commit identities are not those of this head, so the refresher reads
-- the PR's commits once per head and only for a workspace that uses the rule.
SELECT (w.settings ? 'review_independence') AND COALESCE(p.commit_identities->>'head', '') <> @head_sha::text
FROM github_pull_request p
JOIN workspace w ON w.id = p.workspace_id
WHERE p.id = @pr_id;

-- name: SetGitHubPRCommitIdentities :execrows
-- Stores the identities named on the commits of a head. Guarded on the row's
-- head, so commits of a head the PR has moved past are never written.
UPDATE github_pull_request
SET commit_identities = @commit_identities::jsonb
WHERE id = @pr_id AND head_sha = @head_sha::text;
