# Issue lifecycle

## Read issue timeline and grouped counts

Use `multica issue actual-timeline --request-file <path> --output json` to read one page from the actual issue timeline. Use `multica issue table groups --request-file <path> --output json` to read one page of grouped issue counts. Each request file is one strict JSON object accepted by that endpoint. Both commands preserve the response, including metadata and the opaque `next_cursor`; retain the cursor and request subsequent pages yourself until it is `null` within the overall deadline. They do not auto-paginate or turn server errors into empty results.

## Status changes have server side effects


A status change is not cosmetic — the server enqueues or skips agent work based
on it. These are the contracts, not advice.

The rules below name fixed built-in status keys, not category-wide behaviors.
Custom statuses carry lifecycle semantics only — unstarted, started, done
(successful terminal), closed (cancelled terminal) — and do not inherit Backlog
parking, In Review completion, Blocked failure, or In Progress recovery. Use
the built-in key when its behavior is needed; built-in definitions cannot be
edited or archived.

Archive a custom status only after moving every issue off it, completed and
canceled included. An occupied status returns HTTP 409 with code
`issue_status_in_use` and `issue_count`, and stays active; use Settings > View
issues to move them, then retry. When replacing a terminal status preserve the
lifecycle meaning (`done` to `done`, `closed` to `closed`) — never reopen or
cancel completed work just to retire a status. Archival moves nothing
automatically; historical issues on archived statuses stay readable via an
explicit status filter.

- **`backlog`** parks an agent-assigned issue: the assignee is set but no task
  fires. Moving `backlog → todo` (or any non-done/non-cancelled status) enqueues
  the assigned agent then.
- **`in_progress` / `in_review`** are agent-managed CLI mutations, not automatic
  side effects of a task starting or finishing. The runtime brief asks agents to
  write the state the issue is in whenever their work changes it — not from
  the trigger type or the run's lifecycle, and not gated on being the
  assignee. Writes happen whenever the state changes, mid-turn included: a
  turn that advances the issue's own ask sets `in_progress` as soon as that
  is known, so the board shows the work while it runs; a blocker is recorded
  when it is hit; and the turn must not exit with a stale value — delivered
  the issue's own ask → `in_review`; work continues beyond the turn
  (dispatched sub-issues, partial delivery) → `in_progress`; stuck →
  `blocked`. A turn that produces none of the issue's own deliverable —
  answering a question, consulting on work owned elsewhere — writes nothing
  at any point. The kind of activity never decides this: research, design,
  planning, and review all count as the work exactly when they are what the
  issue asks for (a review-the-PR issue is being worked the moment reviewing
  starts). Questions, discussion, or acknowledgements never move the status.
  Squad leaders: dispatching members is not delivery — a dispatch turn leaves
  the parent `in_progress`, moving to `in_review` only when a later re-trigger
  confirms the overall goal is met.
- **`in_review`** is an accepted issue status. Some workflows use it while a PR
  is open and awaiting review; moving to it is an explicit mutation.
- **`done`** on a child issue can wake its parent's assignee (see Stages).
- **`cancelled`** is a terminal, user-driven decision to close the issue. Like
  `done` it enqueues no new agent work, but it does **not** stop tasks already in
  flight — a run in progress keeps going. To stop a running task, cancel the
  task itself.
  A cancelled issue may also be marked as a **duplicate** of another issue.
  When you cancel an issue because the work already exists elsewhere, mark it
  with `multica issue status <id> cancelled --duplicate-of <original>` rather
  than cancelling and explaining in a comment: only the mark links the two.
  The original must not itself be a duplicate, and an issue that others are
  marked as duplicates of cannot be marked; the command reports both refusals.
  (`GET /api/issues/<id>/duplicates` shows both sides; issue responses carry
  the original as `duplicate_of` with its id, identifier, title and status
  while the mark counts). Moving it to any
  status other than `cancelled` removes the mark, so reopen a duplicate only
  when it is really separate work. Marking logs `duplicate_marked` on the
  duplicate and `duplicate_added` on the original; removing the mark logs
  `duplicate_unmarked` / `duplicate_removed` (`multica issue timeline --action`).
- **Failed issue-triggered tasks** may roll an issue from `in_progress` back to
  `todo` when no active task / retry remains — the main server-owned status
  write on the agent-run path.
- **Project workflows** can limit which statuses an issue takes and turn a
  status change into a handoff to another agent. When the per-turn prompt
  carries a `[Project workflow]` block, read `references/projects.md`.


## Claim ownership without duplicating a run

Assigning an active issue to an agent normally starts a run. When the work is
already underway and the write only records ownership or progress, pass
`--no-start` on every command in that flow:

```bash
multica issue assign <issue-id> --to-id <agent-id> --no-start
multica issue update <issue-id> --assignee-id <agent-id> --no-start
multica issue status <issue-id> in_progress --no-start
```

Before self-assigning, check the target issue's comment history for an existing
claim. The server also suppresses a trusted self-assignment when the exact
`(issue, agent)` pair already has a non-terminal task, but deliberately keeps
same-agent handoffs to a fresh issue starting runs — cross-issue serial chains
and triage batches rely on that.

## Design review verdict

A design reviewer records one typed verdict from its own run, never by comment:

```bash
multica issue design-verdict <issue> --attestation <doop-attestation-id> --verdict PASS
multica issue design-verdict <issue> --attestation <id> --verdict CHANGES --findings-file findings.json
```

`findings.json` is a JSON array of `{"severity":"P0|P1|P2|P3","summary":"..."}`;
`CHANGES` needs a P0 or P1. The call needs the run's task token on this issue
(`403 design_verdict_run_required` otherwise). A `PASS` is checked against the
issue's Design url and the doop attestation (canvas, page, frame, complete,
current) and against your independence from the design author; a failed check
is `409` with a `design_*` code, and `404 design_attestation_not_found` or
`503` mean doop has no such attestation or cannot be read. Fix the cause and
call again; the newest verdict per attestation counts.
