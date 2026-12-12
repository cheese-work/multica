-- PR event store (CHE-2298 a1).

-- name: LockGitHubPRForEvent :one
-- Serializes event capture per PR row and returns the current head and state.
SELECT id, workspace_id, head_sha, state, head_repo_same
FROM github_pull_request
WHERE id = $1
FOR UPDATE;

-- name: ListIssueIDsForPR :many
SELECT issue_id FROM issue_pull_request WHERE pull_request_id = $1;

-- name: LockIssueForPREvent :one
-- Key-share-locks the issue so a concurrent DeleteIssue waits for this capture
-- instead of sweeping events before the capture's insert commits. No row means
-- the issue is already gone; the capture must write nothing for it.
-- NOWAIT: capture already holds the PR row lock, and workspace teardown takes
-- issue locks before PR locks. Waiting here would close that cycle (40P01), so a
-- held issue lock fails the capture (55P03); the snapshot tx rolls back whole and
-- the next refresh re-derives the same transition.
SELECT id FROM issue WHERE id = $1 FOR KEY SHARE NOWAIT;

-- name: DeleteIssuePREvents :exec
-- Second-pass sweep, run after DeleteIssue: it sees events a capture committed
-- while DeleteIssue waited on that capture's issue lock.
DELETE FROM issue_pr_event WHERE issue_id = $1 AND workspace_id = $2;

-- name: PREventKindEnabled :one
-- Absent or non-false = enabled; only an explicit false disables one kind.
SELECT COALESCE(
    (w.settings -> 'pr_event_capture' ->> sqlc.arg('kind')::text) IS DISTINCT FROM 'false',
    TRUE
)::boolean AS enabled
FROM workspace w
WHERE w.id = $1;

-- name: GetLatestIssuePREventObservedAt :one
-- Per-head watermark: head order outranks time, so an observation of another
-- head must never mark a current-head event as older.
SELECT max(observed_at)::timestamptz AS observed_at
FROM issue_pr_event
WHERE issue_id = $1 AND pull_request_id = $2 AND head_sha = $3;

-- name: InsertIssuePREvent :execrows
INSERT INTO issue_pr_event (
    workspace_id, issue_id, pull_request_id, kind, head_sha, base_sha, observed_at, dedupe_key, status, previous_head_sha
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (issue_id, pull_request_id, dedupe_key) DO NOTHING;

-- name: GetGitHubPRSnapshotState :one
-- Previous snapshot verdicts, read before UpdateGitHubPRSnapshot overwrites them.
SELECT api_mergeable, checks_rollup_state, snapshot_head_sha
FROM github_pull_request
WHERE id = $1
FOR UPDATE;


-- name: ListNextTurnPREvents :many
-- Events no mid-run delivery will take (CHE-2298 a3): next_turn ones, and
-- accepted ones while the issue has no live run with the PR-event channel. Not
-- filtered by the capture switch: that stops new capture only, stored events
-- keep draining. An event with a receipt still in flight (pending, or carried by
-- a run that is queued, dispatched or has started) is skipped; a receipt that
-- was discarded or whose run ended unstarted leaves the event eligible again.
-- A started carrier is excluded here, not only swept to delivered, so a start
-- between the sweep and this read never makes the event eligible twice. The
-- after_* pair is the caller's cursor: a batch full of causes the rule cannot
-- take now must not hold every later batch back.
-- Action-required kinds of a merged or closed PR are never selected: the
-- lifecycle stop already ran, and a reopen raises its own events.
-- Lifecycle kinds draft, ready and merged are never selected: they report
-- state only, and the pr_merged rule already wakes the issue (CHE-4972). closed has no rule, so it stays.
-- Shape (CHE-9177): the planner must not read every pr.event receipt per event
-- (C00 saw 15 to 27 s, IO/DataFileRead, then JIT on top). The in-flight test is
-- split in two NOT EXISTS arms, one per receipt state, so each reads only the
-- receipts it can match: pending ones (issue_wakeup_receipt_pending_idx) and
-- ones that name a run (idx_issue_wakeup_receipt_pr_event_id_task). A receipt
-- processed with no run can never block an event, and is most of them. The
-- correlation stays in WHERE (a correlated JOIN ON keeps the subquery a
-- SubPlan per row), and the two status arms use IN / NOT IN rather than
-- EXISTS inside the OR, which the planner costs as a per-row SubPlan (cost
-- over jit_above_cost, so JIT compiled every run). Do not fold them back.
-- The carried-receipt probe stays correlated until after the PR join: this
-- bounds the partial index by event without costing a probe for every settled
-- event. The legacy probe also stays correlated to avoid a full receipt scan.
-- The legacy probes open with the event kinds their arms can match, a one-time
-- filter on the outer row, so head_changed and closed events skip them
-- (CHE-12116). Like the pr.event test, the legacy test is split by receipt
-- state: pending receipts (issue_wakeup_receipt_pending_idx) and receipts that
-- name a run (idx_issue_wakeup_receipt_started_legacy_pr). Probing by head SHA
-- alone (issue_wakeup_receipt_head_sha_idx) read every processed-with-no-run
-- receipt of the head, which can never hold the event.
SELECT e.id, e.workspace_id, e.issue_id, e.kind, e.head_sha, e.base_sha, e.observed_at,
       pr.pr_number, pr.repo_owner, pr.repo_name,
       COALESCE(NULLIF(e.previous_head_sha, ''), (
           SELECT prev.head_sha FROM issue_pr_event prev
           WHERE e.kind = 'head_changed'
             AND prev.issue_id = e.issue_id
             AND prev.pull_request_id = e.pull_request_id
             AND prev.head_sha <> e.head_sha
             AND prev.status <> 'superseded'
             AND prev.observed_at < e.observed_at
           ORDER BY prev.observed_at DESC
           LIMIT 1
       ), '')::text AS old_head_sha,
       COALESCE((
           SELECT cr.name FROM github_pull_request_check_run cr
           WHERE e.kind = 'checks_failed'
             AND cr.pr_id = e.pull_request_id
             AND cr.head_sha = e.head_sha
             AND cr.conclusion IN ('failure', 'timed_out', 'cancelled', 'action_required', 'startup_failure')
           ORDER BY cr.ordinal
           LIMIT 1
       ), '')::text AS check_name
FROM issue_pr_event e
JOIN github_pull_request pr ON pr.id = e.pull_request_id
WHERE e.kind NOT IN ('draft', 'ready', 'merged')
  -- The predicate of idx_issue_pr_event_next_turn_pending, stated outright so
  -- the planner matches the partial index (CHE-12441).
  AND e.status IN ('accepted', 'next_turn', 'notified')
  -- An issue in the closed category takes no PR wake (systemWakeupIssueActive):
  -- its events stay stored, untouched, for a reopen, but are not read again on
  -- every tick (CHE-12441). cancelled is the closed built-in; a built-in key
  -- keeps its built-in category whatever the catalog says
  -- (issuestatus.CategoryForBehavior). The issue is probed by primary key per
  -- event; OFFSET 0 keeps that probe from becoming a hashed read of the whole
  -- issue heap.
  AND NOT EXISTS (
      SELECT 1 FROM issue ci
      WHERE ci.id = e.issue_id
        AND (ci.status = 'cancelled'
             OR (ci.status NOT IN ('backlog', 'todo', 'in_progress', 'in_review', 'blocked', 'done')
                 AND EXISTS (
                     SELECT 1 FROM issue_status st
                     WHERE st.workspace_id = ci.workspace_id AND st.key = ci.status AND st.category = 'closed')))
      OFFSET 0)
  AND NOT (e.kind IN ('conflict', 'head_changed', 'checks_failed') AND pr.state IN ('merged', 'closed'))
  AND (e.status = 'next_turn'
       -- A member was told once (notified); an agent or squad holding the issue
       -- takes the event now (CHE-5901). The issue is probed by primary key per
       -- notified event: an IN list here hashed every agent-held issue on each
       -- tick, a full read of the wide issue heap (CHE-12441). OFFSET 0 keeps the
       -- planner from turning the probe back into that hashed read.
       OR (e.status = 'notified'
           AND EXISTS (
               SELECT 1 FROM issue i
               WHERE i.id = e.issue_id AND i.assignee_type IN ('agent', 'squad')
               OFFSET 0))
       -- t.issue_id IS NOT NULL keeps NOT IN equal to NOT EXISTS (chat tasks have no issue).
       OR (e.status = 'accepted'
           AND e.issue_id NOT IN (
               SELECT t.issue_id FROM agent_task_queue t
               JOIN task_pr_event_capability cap ON cap.task_id = t.id
               WHERE t.issue_id IS NOT NULL AND t.status = 'running')))
  -- A pending receipt (not processed yet) holds the event.
  AND NOT EXISTS (
      SELECT 1
      FROM issue_wakeup w
      JOIN issue_wakeup_receipt r ON r.wakeup_id = w.id
      WHERE w.issue_id = e.issue_id
        AND w.system_rule = 'pr_needs_attention'
        AND r.event_type = 'pr.event'
        AND r.payload->>'event_id' = e.id::text
        AND r.processed_at IS NULL)
  -- So does a receipt carried by a run that is queued, dispatched or has started.
  AND NOT EXISTS (
      SELECT 1
      FROM issue_wakeup w
      JOIN issue_wakeup_receipt r ON r.wakeup_id = w.id
      JOIN agent_task_queue t ON t.id = r.task_id
      WHERE w.issue_id = e.issue_id
        AND w.system_rule = 'pr_needs_attention'
        AND r.event_type = 'pr.event'
        AND r.task_id IS NOT NULL
        AND r.payload->>'event_id' = e.id::text
        AND (t.status IN ('queued', 'dispatched') OR t.started_at IS NOT NULL)
        AND pr.id = e.pull_request_id -- keep this probe after the PR join
      OFFSET 0)
  -- Legacy rule receipts for this head hold the event too: pending ones, and
  -- ones carried by a run that is queued, dispatched or has started. Each probe
  -- is a LATERAL LIMIT 1 per legacy rule so the receipt index is entered by
  -- wakeup_id; a plain join let the planner scan the partial index by head SHA
  -- alone.
  AND NOT EXISTS (
      SELECT 1
      FROM issue_wakeup lw
      JOIN LATERAL (
          SELECT 1
          FROM issue_wakeup_receipt lr
          WHERE lr.wakeup_id = lw.id
            AND lr.processed_at IS NULL
            AND lr.event_type IN ('pr.checks_failed', 'pr.mergeability')
            AND lr.payload->>'head_sha' = e.head_sha
            AND lr.payload->>'repo_owner' = pr.repo_owner
            AND lr.payload->>'repo_name' = pr.repo_name
            AND lr.payload->>'pr_number' = pr.pr_number::text
            AND ((e.kind = 'checks_failed' AND lw.system_rule = 'pr_checks_failed' AND lr.event_type = 'pr.checks_failed')
                 OR (e.kind = 'conflict' AND lw.system_rule = 'pr_needs_attention' AND lr.event_type = 'pr.mergeability'
                     AND lr.payload->>'merge_state' = 'DIRTY' AND COALESCE(lr.payload->>'base_sha', '') = e.base_sha))
          LIMIT 1
      ) pending ON true
      WHERE e.kind IN ('checks_failed', 'conflict')
        AND lw.issue_id = e.issue_id
      OFFSET 0)
  AND NOT EXISTS (
      SELECT 1
      FROM issue_wakeup lw
      JOIN LATERAL (
          SELECT 1
          FROM issue_wakeup_receipt lr
          JOIN agent_task_queue lt ON lt.id = lr.task_id
          WHERE lr.wakeup_id = lw.id
            AND lr.task_id IS NOT NULL
            AND lr.event_type IN ('pr.checks_failed', 'pr.mergeability')
            AND lr.payload->>'head_sha' = e.head_sha
            AND lr.payload->>'repo_owner' = pr.repo_owner
            AND lr.payload->>'repo_name' = pr.repo_name
            AND lr.payload->>'pr_number' = pr.pr_number::text
            AND ((e.kind = 'checks_failed' AND lw.system_rule = 'pr_checks_failed' AND lr.event_type = 'pr.checks_failed')
                 OR (e.kind = 'conflict' AND lw.system_rule = 'pr_needs_attention' AND lr.event_type = 'pr.mergeability'
                     AND lr.payload->>'merge_state' = 'DIRTY' AND COALESCE(lr.payload->>'base_sha', '') = e.base_sha))
            AND (lt.status IN ('queued', 'dispatched') OR lt.started_at IS NOT NULL)
          LIMIT 1
      ) carried ON true
      WHERE e.kind IN ('checks_failed', 'conflict')
        AND lw.issue_id = e.issue_id
      OFFSET 0)
  AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR e.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
  AND (sqlc.narg('after_observed_at')::timestamptz IS NULL
       OR (e.observed_at, e.id) > (sqlc.narg('after_observed_at')::timestamptz, sqlc.narg('after_id')::uuid))
ORDER BY e.observed_at, e.id
LIMIT @row_limit
FOR UPDATE OF e SKIP LOCKED;

-- name: MarkPREventNextTurn :exec
-- The fallback owns the event from here: typed delivery takes accepted ones only.
UPDATE issue_pr_event SET status = 'next_turn' WHERE id = @id AND status = 'accepted';

-- name: MarkPREventsNotified :execrows
-- A member was told about these events once: the bridge selects them again only
-- when an agent or squad holds the issue (CHE-5901).
UPDATE issue_pr_event SET status = 'notified' WHERE id = ANY(@ids::uuid[]) AND status = 'next_turn';

-- name: MarkStartedPREventsDelivered :execrows
-- A wake that started carries its receipts' events: a next-turn pr.event
-- receipt's, or the legacy rule's receipt for the same cause (CHE-2540). One
-- UNION arm per receipt kind: an OR of EXISTS cannot be a semi-join, so it plans
-- as a SubPlan per event, or a hashed one that reads every pr.event receipt on
-- each tick (CHE-8956). The outer status check stays for rows changed meanwhile.
-- Bounded lateral matches make the receipt probe depend on the event and its
-- wakeup. Without both bounds the planner may scan a whole partial index per
-- sweep or repeatedly scan it per event, including dead index entries.
UPDATE issue_pr_event e
SET status = 'delivered'
FROM (
    -- A next-turn pr.event receipt names the event.
    SELECT ce.id
    FROM issue_pr_event ce
    JOIN github_pull_request cpr ON cpr.id = ce.pull_request_id
    JOIN LATERAL (
        SELECT 1
        FROM issue_wakeup w
        JOIN LATERAL (
            SELECT 1
            FROM issue_wakeup_receipt r
            JOIN agent_task_queue t ON t.id = r.task_id AND t.started_at IS NOT NULL
            WHERE r.wakeup_id = w.id AND r.event_type = 'pr.event' AND r.task_id IS NOT NULL
              AND r.payload->>'event_id' = ce.id::text
            LIMIT 1
        ) matched ON true
        WHERE w.issue_id = ce.issue_id AND w.system_rule = 'pr_needs_attention'
        LIMIT 1
    ) receipt ON true
    WHERE ce.status IN ('accepted', 'next_turn', 'notified')
      -- Only the fallback bridge writes pr.event receipts, and it never selects
      -- these kinds (CHE-4972); the filter lets idx_issue_pr_event_next_turn_pending
      -- serve this arm (CHE-12441).
      AND ce.kind NOT IN ('draft', 'ready', 'merged')
      AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR ce.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
    UNION
    -- The legacy checks-failed rule's receipt for the same head.
    SELECT ce.id
    FROM issue_pr_event ce
    JOIN github_pull_request cpr ON cpr.id = ce.pull_request_id
    JOIN LATERAL (
        SELECT 1
        FROM issue_wakeup lw
        JOIN LATERAL (
            SELECT 1
            FROM issue_wakeup_receipt lr
            JOIN agent_task_queue lt ON lt.id = lr.task_id AND lt.started_at IS NOT NULL
            WHERE lr.wakeup_id = lw.id AND lr.event_type = 'pr.checks_failed' AND lr.task_id IS NOT NULL
              AND lr.payload->>'head_sha' = ce.head_sha
              AND lr.payload->>'repo_owner' = cpr.repo_owner
              AND lr.payload->>'repo_name' = cpr.repo_name
              AND lr.payload->>'pr_number' = cpr.pr_number::text
            LIMIT 1
        ) matched ON true
        WHERE lw.issue_id = ce.issue_id AND lw.system_rule = 'pr_checks_failed'
        LIMIT 1
    ) receipt ON true
    WHERE ce.kind = 'checks_failed'
      AND ce.status IN ('accepted', 'next_turn', 'notified')
      AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR ce.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
    UNION
    -- The legacy mergeability rule's DIRTY receipt for the same head and base.
    SELECT ce.id
    FROM issue_pr_event ce
    JOIN github_pull_request cpr ON cpr.id = ce.pull_request_id
    JOIN LATERAL (
        SELECT 1
        FROM issue_wakeup lw
        JOIN LATERAL (
            SELECT 1
            FROM issue_wakeup_receipt lr
            JOIN agent_task_queue lt ON lt.id = lr.task_id AND lt.started_at IS NOT NULL
            WHERE lr.wakeup_id = lw.id AND lr.event_type = 'pr.mergeability' AND lr.task_id IS NOT NULL
              AND lr.payload->>'head_sha' = ce.head_sha
              AND lr.payload->>'repo_owner' = cpr.repo_owner
              AND lr.payload->>'repo_name' = cpr.repo_name
              AND lr.payload->>'pr_number' = cpr.pr_number::text
              AND lr.payload->>'merge_state' = 'DIRTY'
              AND COALESCE(lr.payload->>'base_sha', '') = ce.base_sha
            LIMIT 1
        ) matched ON true
        WHERE lw.issue_id = ce.issue_id AND lw.system_rule = 'pr_needs_attention'
        LIMIT 1
    ) receipt ON true
    WHERE ce.kind = 'conflict'
      AND ce.status IN ('accepted', 'next_turn', 'notified')
      AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR ce.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]))
) carried
WHERE e.id = carried.id
  AND e.status IN ('accepted', 'next_turn', 'notified')
  -- Every arm above yields only these kinds; stated here so the target rows are
  -- read through idx_issue_pr_event_next_turn_pending, not the whole history.
  AND e.kind NOT IN ('draft', 'ready', 'merged');

-- name: RetireClosedPRActionEvents :execrows
-- An action-required event of a merged or closed PR that missed the lifecycle
-- stop (SupersedeOpenPREventsForPR: stored after it, or before it existed) is
-- never selected by ListNextTurnPREvents, so it would wait forever and be read
-- on every tick (CHE-12441). It is retired as the stop would have done; a
-- reopen raises its own events. An event being delivered has status
-- delivering and is left to finish. Events of a closed issue are not touched:
-- a reopened issue still takes them.
UPDATE issue_pr_event e
SET status = 'superseded'
FROM github_pull_request pr
WHERE pr.id = e.pull_request_id
  AND pr.state IN ('merged', 'closed')
  AND e.status IN ('accepted', 'next_turn', 'notified')
  AND e.kind IN ('conflict', 'head_changed', 'checks_failed')
  -- Implied by the kind list; stated so the rows are read through
  -- idx_issue_pr_event_next_turn_pending.
  AND e.kind NOT IN ('draft', 'ready', 'merged')
  AND (sqlc.narg('workspace_ids')::uuid[] IS NULL OR e.workspace_id = ANY(sqlc.narg('workspace_ids')::uuid[]));

-- name: LatestPRConflictBase :one
-- The base commit of the newest conflict the snapshot pipeline captured for a
-- head: the legacy mergeability wake records it, so a conflict on a new base of
-- the same head is not taken for the cause that wake carried (CHE-2540).
SELECT e.base_sha
FROM issue_pr_event e
JOIN github_pull_request pr ON pr.id = e.pull_request_id
WHERE e.issue_id = @issue_id
  AND pr.repo_owner = @repo_owner AND pr.repo_name = @repo_name AND pr.pr_number = @pr_number
  AND e.kind = 'conflict' AND e.head_sha = @head_sha
ORDER BY e.observed_at DESC, e.id DESC
LIMIT 1;

-- name: PREventCarriesLegacyWake :one
-- A pr.event wake already carries the cause the legacy PR rule is about to
-- queue: the event was delivered, a typed live notice of it is in flight
-- (delivering: pending or claimed, not yet acknowledged), or a receipt for it is
-- in flight (pending, or on a run that is queued, dispatched or has started). A
-- failed or unacknowledged notice returns the event to next_turn, where the
-- fallback wake carries it (CHE-2600). A conflict is matched on its base commit
-- too. The legacy side of the CHE-2540 coalescing.
SELECT EXISTS (
    SELECT 1
    FROM issue_pr_event e
    JOIN github_pull_request pr ON pr.id = e.pull_request_id
    WHERE e.issue_id = @issue_id
      AND pr.repo_owner = @repo_owner AND pr.repo_name = @repo_name AND pr.pr_number = @pr_number
      AND e.kind = @kind AND e.head_sha = @head_sha
      AND (e.kind <> 'conflict' OR e.base_sha = @base_sha::text)
      AND (e.status IN ('delivering', 'delivered')
           OR EXISTS (
               SELECT 1
               FROM issue_wakeup w
               JOIN issue_wakeup_receipt r ON r.wakeup_id = w.id
               LEFT JOIN agent_task_queue t ON t.id = r.task_id
               WHERE w.issue_id = e.issue_id
                 AND w.system_rule = 'pr_needs_attention'
                 AND r.event_type = 'pr.event'
                 AND r.payload->>'event_id' = e.id::text
                 AND (r.processed_at IS NULL OR t.status IN ('queued', 'dispatched') OR t.started_at IS NOT NULL))))::boolean;

-- name: PREventCoveredByLegacyWake :one
-- Whether a legacy PR rule wake already carries this stored event. The sweep
-- reads this under the issue lock, so a legacy receipt that committed after the
-- event was selected still keeps the event from a second wake (CHE-2540).
SELECT EXISTS (
    SELECT 1
    FROM issue_pr_event e
    JOIN github_pull_request pr ON pr.id = e.pull_request_id
    JOIN issue_wakeup lw ON lw.issue_id = e.issue_id
    JOIN issue_wakeup_receipt lr ON lr.wakeup_id = lw.id
    LEFT JOIN agent_task_queue lt ON lt.id = lr.task_id
    WHERE e.id = @event_id
      AND lr.payload->>'head_sha' = e.head_sha
      AND lr.payload->>'repo_owner' = pr.repo_owner
      AND lr.payload->>'repo_name' = pr.repo_name
      AND lr.payload->>'pr_number' = pr.pr_number::text
      AND ((e.kind = 'checks_failed' AND lw.system_rule = 'pr_checks_failed' AND lr.event_type = 'pr.checks_failed')
           OR (e.kind = 'conflict' AND lw.system_rule = 'pr_needs_attention' AND lr.event_type = 'pr.mergeability'
               AND lr.payload->>'merge_state' = 'DIRTY' AND COALESCE(lr.payload->>'base_sha', '') = e.base_sha))
      AND (lr.processed_at IS NULL OR lt.status IN ('queued', 'dispatched') OR lt.started_at IS NOT NULL)
)::boolean AS covered;

-- name: PREventQueuedNoted :one
SELECT EXISTS (
    SELECT 1 FROM activity_log
    WHERE issue_id = @issue_id AND details->>'event_id' = @event_id::text
)::boolean;

-- name: LastWorkingAgentOnIssue :one
-- The agent that most recently ran on an issue and can still run: the PR-action
-- fallback when a member holds the issue and no PR author resolves, so the
-- notice reaches an agent rather than the member (CHE-5837).
SELECT a.*
FROM agent_task_queue t
JOIN agent a ON a.id = t.agent_id
WHERE t.issue_id = @issue_id
  AND t.started_at IS NOT NULL
  AND a.workspace_id = @workspace_id
  AND a.archived_at IS NULL
  AND a.runtime_id IS NOT NULL
ORDER BY t.started_at DESC
LIMIT 1;
