# Workflows

A workflow is a named, ordered set of status columns. A column may hand the
issue to a handler (agent, squad, member, project lead or issue creator) and
may name next, "needs changes" and guarded exit statuses. A project opts in;
what a run sees and how status writes behave under one is in
[projects.md](projects.md#project-workflows). This file is the command surface
for reading and editing the workflow itself.

Reads work for any workspace member. Writes are owner/admin only.

```bash
multica workflow list --output json
multica workflow get <workflow-id> --output json      # steps, instructions, rules
```

`workflow get` prints each step under `steps`: `status_key`, `handler`,
`instructions`, `next_status_key`, `back_status_key` and `edges`
(guarded exits: `[{"to","guard","timeout","on_timeout"}]`; PR guards need a
`timeout`).

## Lint a workflow

```bash
multica workflow lint <workflow-id> --output json
multica workflow lint --all
```

Prints findings per rule (`WF###`, level, step, message, hint). Exit status is
non-zero when any unwaived error exists; warnings and infos do not fail it.
Give a workflow id or `--all`, not both.

## Change one step's instructions

```bash
multica workflow set-instructions <workflow-id> --status in_progress --file ./step.md
```

Reads the workflow, replaces only the `instructions` of the step whose
`status_key` equals `--status`, saves, and prints the server readback. Every
other step is sent back unchanged. It fails without sending anything when
`--status` matches no step or more than one. Prefer this over `workflow update`
for a wording change.

## Replace steps or change run rules

```bash
multica workflow update <workflow-id> --steps-file ./steps.json
multica workflow update <workflow-id> --max-runs-per-issue 30 --include-child-prs=false
```

- `--steps-file` holds the FULL steps array in the shape `workflow get`
  prints. It replaces all steps, so start from a fresh `workflow get` and edit
  that, never from memory.
- `--max-runs-per-issue N` (1 to 1000) caps the runs one issue can use before
  the engine blocks it; `0` restores the default of 15.
- `--include-child-prs=false` stops PR guards from reading the PRs of
  sub-issues.
- A rule flag left out keeps its value; rule flags work with or without
  `--steps-file`.

Always read the printed readback. A rejected steps array changes nothing.

An agent task token cannot write steps or step instructions. Propose the
change with `multica config propose workflow.steps` or `workflow.step.instructions`
and post it with `multica decision request --action-file`; see `decisions.md`.

An instruction edit changes what every future run on every issue in the
workflow is told, so it is a standing-instruction change: follow the
workspace's own change process before running it.

## Run budget

```bash
multica issue budget get <issue-id> --output json
```

- `get` shows the runs used in the issue's budget window, the limit in force,
  its state and what a suggested raise would leave.
- `multica issue budget raise [--runs N]` and `multica issue budget top-up`
  open a spend decision request and print its approve URL. They change nothing
  themselves: an owner approves with a passkey in the web app, which a CLI
  credential cannot do.
- With a PAT, a person runs them and the request is the A1d spend request.
- With a task token, an agent that hit the cap runs the same command (add
  `--for <user-id>` inside an issue task). It creates an action proposal
  (`decision propose`, see `decisions.md`) and prints the card link. The agent
  never raises its own budget: the proposal waits for a person's approval.

## Inbound webhook endpoints

A step guard `webhook(name)` waits for a signed event posted to a named
endpoint of the workflow. Writes are owner/admin only; the secret is printed
once by `create` and `rotate` and cannot be read back.

```bash
multica workflow webhook create <workflow-id> --name <name> [--rate-per-min 60]
multica workflow webhook rotate <workflow-id> --name <name>    # old secret valid 24 h
multica workflow webhook disable <workflow-id> --name <name>   # cannot be undone
multica workflow webhook list <workflow-id>                    # never shows secrets
```

`--name` is the name written in `webhook(name)`: 1-32 characters of
`a-z`, `0-9`, `_` or `-`. `--rate-per-min` is 1-6000.

## Entry gates

A step's `entry` list holds gates that a status move into the step must meet:
`{"guard": "<kind>", "mode": "off|warn|block", "param": "..."}`. In `block`
the move is refused with `409`, the failed `fact` and a `fix`; a member can
pass it with `entry_gate_override_reason` unless `member_override` is `false`.
Core kinds that read what an agent wrote or the PR state: `intake_simple`
(needs `param`), `qa_proof`, `red_proof`, `intake_po`, `outcome_measured`,
`pr.none_open`. None is an edge guard.

`red_proof` takes no `param`. It holds once any comment on the issue, at any
time, has a `RED:` line (a `https://` link as the value, or a closed fenced
block with content right after it) and a separate `Base: <sha>` line (7 to 40
hex characters, outside the proof) in the same comment. Hex inside the proof
does not count. It reads the whole history, so a return from review passes once
proof exists. In `block` mode PR-fact edges into the step (for example
`pr.checks_red`) meet it too. Put it on `in_progress` of a Bug workflow so no
fix starts without a failing proof:

````
RED:
```
expected 200, got 500
```
Base: 3df5044a93
````

## Gate evaluations

A step that names a `plugin(<key>, <hook>)` entry gate writes one evidence row
per entry gate per status write: the verdict (`allow`, `deny`, `error`,
`stale`), the reason, and how the write ended (`committed`, `refused`, `stale`,
`error`). Rows are kept 30 days. Any member may read them; rows of issues in a
project the caller cannot see are left out.

```bash
multica workflow gate-evaluations <workflow-id> [--since 72h] [--until <time>] [--limit 1000]
multica workflow gate-evaluations <workflow-id> --since 72h --compare <core-gate> '<plugin-gate>' --output json
```

`--since` and `--until` take an RFC 3339 time or a duration back from now. With
`--compare` the core gate and the plugin gate are paired per attempt. Each
attempt prints `match` (equal verdicts), `mismatch`, `error` (a gate or its
plugin failed, or the attempt has no row for one of the two), `stale` (the write
was refused with 409) or `gap` (a committed move into the step with no row,
from issue activity). The same read is
`GET /api/issue-workflows/<id>/gate-evaluations?since=&until=` (also under
`/api/workflows/<id>/...`).

## Route, description history, urgent orphans

- `multica issue route <id> --status <key> --reason "<1-500 chars>" --confidence <0-1> [--owner <name> | --owner-id <uuid>] [--expected-revision <n>] [--no-start]`
  moves an issue and records the reason and confidence in one call. Use it from
  a routing step. Without `--owner` the project workflow picks the handler, as
  with `issue status`; an explicit owner (member, agent or squad) replaces it.
  Keeping the status and changing only the owner is allowed; the same status
  and owner is refused with 409. `--no-start` starts no run, not even the
  handler's, unless the caller is an agent run on this issue and the handler is
  another agent: that route is the handoff, so the handler's run starts.
  `--expected-revision` refuses the route if the issue changed.
- `multica issue description history <id> [--output json]` lists the recorded
  description revisions. `multica issue description diff <id> --from N --to M`
  prints the unified diff between two of them. Read these before you rewrite a
  description someone else edited.
- `multica issue urgent-orphans [--output json]` lists open urgent issues with
  no queued, dispatched or running task and no enabled wakeup. The PULSE sweep
  reads it so an urgent issue never sits unowned. Read-only.
- `multica issue review-findings [--days 14] [--limit 10] [--list] [--output json]`
  prints the most frequent review finding categories of the last days; `--list`
  prints each finding. Run the top categories as a pre-check before you ask for
  review. A reviewer tags every finding: `multica issue status <id> <status>
  --finding "P1@missing_rollback:<summary>"`; `P1:<summary>` without a category
  still works until the workspace setting `review_findings_category.mode` is
  `required` (default `optional`; the flip to `required` is tracked in CHE-9416,
  readiness: `--list --days 7` shows no `uncategorized` finding). From round 2 on, a new P0 or P1
  that round 1 did not list needs `@revision` (the revision introduced it), or
  the server refuses the verdict (`review_round_new_blocker`). The three
  refusals (`review_verdict_findings_required`, `review_finding_category_required`,
  `review_round_new_blocker`) carry `cli_form`, the `--finding` form to send.
  `review_round_new_blocker` also says "update the multica CLI" and sets
  `client_outdated: true` (with `client_version`, `min_client_version`) when your
  CLI is older than `0.10.0-20261125-1520`; an unknown version (`dev`) is never
  flagged. Read-only.
- `multica issue workflow escalate <id> --reason "<why>" [--output json]` moves
  an issue that follows Quick back to the full workflow it followed before.
  `--reason` is required; `--reason rollback` needs no Estimate. The server
  picks the target from the issue's newest Quick entry; you cannot name one.
  From `todo` or `investigating` the issue needs an `Estimate:` line in its
  description or a comment, unless the reason is `rollback`. With no live task
  the issue enters the full workflow's step now; with a live task the switch is
  pending and applies after the last task ends. An issue that never followed
  Quick, or has no record of entering it, is refused.
