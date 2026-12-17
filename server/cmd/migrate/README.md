# Migration runner operations

## Upstream v0.7.1 migrations renumbering

Upstream v0.7.1 migrations 593 and 594 collide with the fork's
`593_chat_continuation` and `594_chat_message_auth_provenance`.
The fork files keep their names. A refreshed live open-PR check found that
PR #484 reserves numbers through 736, so the new upstream migrations use the next free numbers:

- `593_runtime_profile_add_devin` becomes `737_runtime_profile_add_devin`.
- `594_agent_task_process_cleanup_index` becomes `738_agent_task_process_cleanup_index`.

Both up and down files are byte-identical to upstream tag
`v0.7.1` (`aec9b0b1699939a6d993da9ca2ebd2c62900a8e0`).
The migration runner registers invalid-index cleanup under the new 738
version. These upstream versions have not previously run on the fork, so
there is no historical version-row mapping or replay requirement.

The 737 rollback rejects new Devin runtime profiles but retains existing
rows. The 738 rollback drops only the process-cleanup lookup index.
Agents do not run production migrations or deploy this sync.

## Squad leader failure marker renumbering

Migration `614_squad_leader_failure_marker` replaces the later-merged
`593_squad_leader_failure_marker` filename to remove its numeric-prefix
collision with `593_chat_continuation`. The chat-continuation migration is
unchanged. Numbers 594 through 613 are reserved by the channel-origin stack;
none of those migrations or the draft chat-auto-compaction migration replaces
`capture_issue_collaboration_wakeup`.

Migration versions are file basenames, not numeric prefixes. A database that
already recorded `593_squad_leader_failure_marker` therefore runs the identical
SQL again and records `614_squad_leader_failure_marker` as a new version. Leave
the historical version row intact. The up migration contains only
`CREATE OR REPLACE FUNCTION`, so reapplication preserves the function identity
and existing trigger while continuing to exclude `squad_leader_failed` from
collaboration wakeup capture. No migration-runner name map entry is needed.

The down migration restores capture of marker changes; reapplying the up
migration suppresses them again. Application rollback alone does not require
rolling back this function. Production deployment remains gated on Cheese.

## Prebuild the per-agent active task index

Migration `99zzzz58` (upstream 789) builds `idx_agent_task_queue_agent_active`, a partial index on
the in-flight task statuses. The index itself is small, but a concurrent build
still scans the whole `agent_task_queue` heap twice and waits for every
transaction that started before it. Migration `99zzzz59` (upstream 790) then raises the `status`
column's statistics target to 1000 and runs `ANALYZE agent_task_queue`, which
reads a sample of up to 300k rows.

Both run during backend startup, whose Helm startup probe allows ten minutes.
On a large production table, check for long-running transactions and run the
steps in a low-traffic window before deploying. Run each statement by itself
and outside a transaction:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_agent_active
    ON agent_task_queue (agent_id) INCLUDE (status)
    WHERE status IN ('dispatched', 'running', 'waiting_local_directory');
```

```sql
ALTER TABLE agent_task_queue ALTER COLUMN status SET STATISTICS 1000;
```

```sql
ANALYZE agent_task_queue;
```

Confirm the index is usable and the planner sees rows in both active-status
partial indexes. `reltuples` should be close to the current number of
in-flight tasks; a value of `0` means the sample missed them and the planner
cannot tell the two indexes apart:

```sql
SELECT c.relname, c.reltuples, i.indisvalid, i.indisready, i.indislive
FROM pg_class c
JOIN pg_index i ON i.indexrelid = c.oid
WHERE c.oid IN (
    to_regclass('idx_agent_task_queue_agent_active'),
    to_regclass('idx_agent_task_queue_runtime_active')
);
```

A per-agent lookup should then use the new index with `agent_id` in its index
condition:

```sql
EXPLAIN (ANALYZE, BUFFERS)
SELECT count(*) FROM agent_task_queue
WHERE agent_id = '<agent-id>'
  AND status IN ('dispatched', 'running', 'waiting_local_directory');
```

Migration `99zzzz58` then becomes a fast no-op, and `99zzzz59` repeats the idempotent
`ALTER` and one more `ANALYZE`. If an interrupted manual build leaves the index
invalid, drop it with `DROP INDEX CONCURRENTLY` and retry the standalone build
before deploying; the migration runner also registers invalid-index cleanup
for an interrupted startup build.

Application rollback is compatible with the extra index and the statistics
target, so leave both in place.

## Prebuild the chat-session delete lookup index

Migration 472 builds `idx_agent_task_queue_chat_session`, which keeps the
legacy `chat_session` foreign-key delete action from scanning the global task
queue for every deleted chat. Its ordered keys also continue to cover
`AdvanceCancelledChatSessionPointer` after migration 473 removes the narrower
migration 465 index. The replacement includes every task attached to a chat,
so measure the eligible population before scheduling the build:

```sql
SELECT count(*) AS indexed_rows
FROM agent_task_queue
WHERE chat_session_id IS NOT NULL;
```

Migrations run during backend startup, whose Helm startup probe allows ten
minutes. On a large production table, check for long-running transactions and
prebuild the index in a low-traffic window. Run the statement by itself and
outside a transaction:

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_chat_session
ON agent_task_queue (chat_session_id, created_at DESC)
WHERE chat_session_id IS NOT NULL;
```

Confirm the build is usable before deploying:

```sql
SELECT indexrelid::regclass AS index_name,
       pg_size_pretty(pg_relation_size(indexrelid)) AS size,
       indisvalid,
       indisready,
       indislive
FROM pg_index
WHERE indexrelid = to_regclass('idx_agent_task_queue_chat_session');
```

Migration 472 then becomes a fast no-op. Migration 473 only drops the narrower
index concurrently and does not scan `agent_task_queue`; migration 474 builds a
single-column index on `dingtalk_bot_identity`, not the global task table. If an
interrupted manual build leaves the replacement index invalid, drop that invalid
index concurrently and retry the standalone build before deploying. The
migration runner also registers invalid-index cleanup so an interrupted startup
build can recover on its next attempt.

Application rollback is compatible with the extra index, so leave it in place.
A full database rollback restores migration 465's narrower index before dropping
the replacement, but returns chat-session deletes to the global task-table scan.

## Issue description search index retirement

Migrations 463 and 464 retire the two historical issue-description search
indexes: `idx_issue_description_bigm` and `idx_issue_description_trgm`.
`SearchIssues` now scans the selected workspace's issue candidates and evaluates
description matches during projection, so neither global description GIN is
read. Fresh installs also skip migration 139's historical trigram build. Do not
repair or recreate these indexes after applying migrations 463 and 464.

The down migrations restore the trigram index everywhere and also restore the
CJK-friendly bigram index where `gin_bigm_ops` is available. Both use
`CREATE INDEX CONCURRENTLY` and retry safely after an interrupted build.

These migrations run during backend startup. A concurrent drop can wait for old
transactions, so for multi-gigabyte production indexes prefer a low-traffic
window: check for long-running transactions, then run each statement separately
and outside a transaction before deploying:

```sql
DROP INDEX CONCURRENTLY IF EXISTS idx_issue_description_bigm;
DROP INDEX CONCURRENTLY IF EXISTS idx_issue_description_trgm;
```

The subsequent migrations become fast no-ops. If startup performs a drop and
is interrupted, `IF EXISTS` makes the next run retry safely; one index may
remain until that retry completes. Rolling back to the current candidate-first
search remains functionally correct without either index, but rolling back to
the legacy search can make description queries much slower or time out until
the database rollback rebuilds the indexes. Rebuilding up to two multi-gigabyte
GIN indexes is not immediate; verify every restored index is live, ready, and
valid before relying on it:

```sql
SELECT indexrelid::regclass AS index_name, indisvalid, indisready, indislive
FROM pg_index
WHERE indexrelid IN (
    to_regclass('idx_issue_description_bigm'),
    to_regclass('idx_issue_description_trgm')
);
```

## Comment content search index retirement

Migrations 454 and 455 retire both historical comment-content search indexes:
`idx_comment_content_bigm` on pg_bigm deployments and the portable
`idx_comment_content_trgm` fallback. `SearchIssues` now scans comments through
`idx_comment_workspace` and evaluates content matches during aggregation, so it
no longer reads either global content GIN. Fresh installs also skip migration
140's historical fallback build. Do not repair or recreate these indexes after
applying migrations 454 and 455.

The down migrations restore exactly one historical index with
`CREATE INDEX CONCURRENTLY`: migration 454 restores the pg_bigm index where
`gin_bigm_ops` is available, while migration 455 restores the pg_trgm fallback
everywhere else.
Both restore the original `LOWER(content)` expression and retry safely after an
interrupted concurrent build.

These migrations run during backend startup. A concurrent drop waits for old
transactions, and the Helm startup probe allows ten minutes before restarting
the pod. For the multi-gigabyte production index, prefer a low-traffic window:
check for long-running transactions, then run each statement separately and
outside a transaction before deploying:

```sql
DROP INDEX CONCURRENTLY IF EXISTS idx_comment_content_bigm;
DROP INDEX CONCURRENTLY IF EXISTS idx_comment_content_trgm;
```

The subsequent migrations become fast no-ops. If startup performs the drop and
is interrupted instead, `IF EXISTS` makes the next run retry safely; one index
may remain until that retry completes. Dropping the large relation can also
produce a short I/O spike as storage is reclaimed.

An application rollback remains functionally correct without either index, but
legacy search can be much slower. Database rollback must rebuild the selected
GIN and is not immediate; verify the restored index is live, ready, and valid
before relying on the old query's performance:

```sql
SELECT indexrelid::regclass AS index_name, indisvalid, indisready, indislive
FROM pg_index
WHERE indexrelid IN (
    to_regclass('idx_comment_content_bigm'),
    to_regclass('idx_comment_content_trgm')
);
```

## Build the issue properties bigram index after installing pg_bigm

Migration 446 builds `idx_issue_properties_bigm`, the index behind the prefilter
that scalar `contains` property filtering puts in front of its per-key ILIKE.
The runner only executes it where the `gin_bigm_ops` operator class is
installed; everywhere else the version is recorded with its SQL skipped, and the
filter keeps working without index acceleration.

That record is permanent, so a database that gains `pg_bigm` later never builds
the index on its own. Check first:

```sql
SELECT indexrelid::regclass AS index_name, indisvalid, indisready, indislive
FROM pg_index
WHERE indexrelid = to_regclass('idx_issue_properties_bigm');
```

If the index is missing, create it out of band. Run each statement separately
and outside a transaction so the concurrent build is valid:

```sql
CREATE EXTENSION IF NOT EXISTS pg_bigm;
DROP INDEX CONCURRENTLY IF EXISTS idx_issue_properties_bigm;
CREATE INDEX CONCURRENTLY idx_issue_properties_bigm
    ON issue USING gin (LOWER(properties::text) gin_bigm_ops);
ANALYZE issue;
```

The `ANALYZE` is not optional and not a formality. Building an expression index
does not collect statistics for its expression, and until they exist the
planner has nothing to judge the index by: it falls back to a pattern-length
heuristic that estimates a single-character needle at 5% of the table and
leaves `contains` on a sequential scan, with the index built, valid and unused.
Migration 447 does this after 446; an out-of-band build has to do it itself.

Keep the expression exactly as written: the predicate is
`LOWER(properties::text) LIKE LOWER(...)`, and an `ILIKE`-shaped or
non-lowered index would never be used (pg_bigm 1.2 on RDS has no ILIKE index
scan — the constraint migration 036 hit).

Confirm the statistics landed:

```sql
SELECT count(*) FROM pg_statistic WHERE starelid = 'idx_issue_properties_bigm'::regclass;
```

## Migration 627 renumbering

Three migrations were merged with prefix 627, which fails
`TestMigrationNumericPrefixesAreUnique` (CHE-1824). Only one keeps 627:

- `627_notification_channel_preference` keeps its number. `628_notification_channel_preference_index`
  builds an index on its table, so it must stay before 628.
- `627_agent_task_queue_context` is now `630_agent_task_queue_context`.
- `627_unpin_archived_chat_sessions` is now `653_unpin_archived_chat_sessions`.

Migration versions are file basenames, not numeric prefixes, and the runner
applies every file whose version is not in `schema_migrations`, in sorted
order, with no check against the highest applied number. A database that
already recorded an old name therefore runs the identical SQL again under the
new name and records the new version. Leave the historical version rows intact.

Reapplication is a no-op for both renamed files:

- the context migration is `ADD COLUMN IF NOT EXISTS` for two nullable columns,
  and its down is `DROP COLUMN IF EXISTS`;
- the unpin migration is one `UPDATE ... SET pinned_at = NULL WHERE status =
  'archived'`. Handlers keep archived rows unpinned, so a rerun changes nothing
  that a normal write would not. Its down is `SELECT 1`.

The SQL bytes are unchanged. No migration-runner name map entry is needed.
Numbers 631 to 649 are claimed or reserved by open pull requests (wakeups,
inbox) and 650 to 652 by the DM reply record, so 653 is the next free number
on 2026-10-16. Production deployment remains gated on Cheese.

## Upstream v0.6.3 workflow migrations renumbering

Upstream v0.6.3 ships nine project-workflow migrations whose prefixes (573 to
579, 581, 582) collide with fork migrations already applied on deployed
databases. The fork files keep their names. The nine upstream files are new to
this fork, so no database has recorded them, and they take the next free
numbers in their original order (CHE-1837):

- `573_issue_workflow` is now `657_issue_workflow`
- `574_issue_workflow_pkey_index` is now `658_issue_workflow_pkey_index`
- `575_issue_workflow_primary_key` is now `659_issue_workflow_primary_key`
- `576_issue_workflow_workspace_name_index` is now `660_issue_workflow_workspace_name_index`
- `577_project_workflow_id` is now `661_project_workflow_id`
- `578_agent_task_workflow_step` is now `662_agent_task_workflow_step`
- `579_wakeup_skip_handed_to_agent` is now `663_wakeup_skip_handed_to_agent`
- `581_issue_workflow_is_default` is now `664_issue_workflow_is_default`
- `582_issue_workflow_default_index` is now `665_issue_workflow_default_index`

These nine were first renumbered to `656`–`664`. Fork `main` then took
`656_dm_channel_default_off` (CHE-1848). That migration is published, so it
keeps its name, and the nine unmerged workflow migrations moved up by one, to
`657`–`665` in the same order. No database has recorded either set of names.
The rename is pure: the up and down SQL bytes of the nine match upstream.

The SQL bytes are unchanged. The runner name map entries for the three index
migrations follow the new names. `allowedForkCollisions` gains no entry. A later
upstream sync must delete these nine upstream filenames when it re-adds them,
or the workflow tables would be created twice.

Migration `666_wakeup_handoff_write_tag` is fork-only. It replaces
`capture_issue_wakeup` from `663_wakeup_skip_handed_to_agent` so a write that
hands an issue to an agent no longer drops that agent's issue-event receipts at
capture (CHE-1837). The receipts carry the write's id and the handler consumes
them once the agent's run exists, so a stop between commit and enqueue cannot
lose the change. A later upstream sync keeps `666` after the re-added upstream
function body, or the zero-delivery window returns.

## Agent task queue compaction columns

Migration `655_agent_task_queue_compact` adds `task_kind`, `compact_reason` and
`compact_trigger_tokens` to `agent_task_queue` (CHE-1807). It was `629_` on the
PR branch, which collided with `629_chat_session_title_trgm_index` on `main`.
It never reached `main`, so no ledger row exists under the old name. It does not
depend on `630_agent_task_queue_context`. Numbers 631 to 649 are claimed by open
wakeup and inbox pull requests, 650 to 652 by the DM reply record, 653 by the
unpin migration and 654 by the chat message `sent_via` validation, so 655 is the
next free number on 2026-10-17. Production deployment remains gated on Cheese.

## Upstream v0.6.4 migration renumbering

Upstream v0.6.4 ships two migrations whose prefixes (583, 584) collide with
fork migrations already applied on deployed databases. The fork files keep their
names. The two upstream files are new to this fork, so no database has recorded
them, and they take the next free numbers after `main`'s `670` (CHE-1900; they were 669 and 670, then 670 and 671, until main took 669 for `chat_fork_source_message` and 670 for `run_gate_event` on 21 Oct 2026):

- `583_runtime_profile_add_muse` is now `671_runtime_profile_add_muse`
- `584_quick_action_optional_target` is now `672_quick_action_optional_target`

The SQL bytes are unchanged. `allowedForkCollisions` gains no entry. A later
upstream sync must delete these two upstream filenames when it re-adds them, or
the `muse` runtime profile and the optional quick-action target would be applied
twice. Open pull requests that claim 671 or later renumber after this one merges.

## Upstream v0.7.0 migration renumbering

Upstream v0.7.0 adds eight migrations with prefixes 585 through 592. Those
prefixes already belong to shipped fork migrations. The fork files retain
their names. The upstream migrations take 678 through 685, after the fork's
677, in their original order (CHE-2005):

- `585_issue_workflow_owner` is now `678_issue_workflow_owner`
- `586_cloud_agent_connection` is now `679_cloud_agent_connection`
- `587_cloud_agent_connection_provider_index` is now `680_cloud_agent_connection_provider_index`
- `588_daemon_token_owner` is now `681_daemon_token_owner`
- `589_member_delegation_day` is now `682_member_delegation_day`
- `590_member_delegation_day_unique_index` is now `683_member_delegation_day_unique_index`
- `591_member_delegation_day_primary_key` is now `684_member_delegation_day_primary_key`
- `592_runtime_shared_with` is now `685_runtime_shared_with`

The up and down SQL bytes are unchanged. The runner's concurrent-index name
map uses the new prefixes. No collision exception is added. A later sync
must not reintroduce these upstream filenames under their original prefixes.

## Chat migration renumbering

PR 315 added `678_chat_message_decision_answer` and `679_chat_message_lineage`
after `main` already held `678_issue_workflow_owner` and
`679_cloud_agent_connection`. The chat migrations take the next free prefixes
(CHE-2028):

- `678_chat_message_decision_answer` is now `687_chat_message_decision_answer`
- `679_chat_message_lineage` is now `688_chat_message_lineage`

The up and down SQL bytes are unchanged. Both statements use `IF NOT EXISTS`,
so a database that already applied the old names re-runs them safely.

## Upstream v0.10.0 migrations renumbering

The merge of upstream `v0.10.0` (CHE-6210) brings 47 migrations, upstream `614`–`660`, above the merge base.
The runner applies `up` files in byte order of the file name, and the lexically last migration on this tree outside the incoming set is `999x_merge_queue_state_pr_uidx` (added by `origin/main`; `_` sorts after digits, so it sorts after any `999x01`).
No all-digit prefix sorts after `999x_`, so the incoming migrations take the letter-suffix prefixes `99zz01`–`99zz47` (`999y_` stays free for `main`; they were `999p01`–`999p47` until `main` reached `999x`, then `999z01`–`999z47` until `main` added `999z_decision_backing_lane_uidx`, then `99zz01`–`99zz47` until `main` added the `99a_`–`99g_` migrations, which sort after every `999…` stem; `99zz` sorts after `99g_`, and `main`'s next `99h_`–`99z_` stems stay below it), in upstream order
(`renumber-map.json` holds the full `{from, to}` map; `node scripts/migration-order-check.mjs` checks it). The same file names a stem,
so every registry key in `main.go` that named an incoming stem (25 `concurrentIndexCleanups` entries) uses the new stem.

Examples:

- `614_project_creator` is now `99zz01_project_creator`
- `617_connected_apps` is now `99zz04_connected_apps`
- `659_issue_view_preference_projects_page` is now `99zz46_issue_view_preference_projects_page`
- `660_inbox_item_snoozed_at` is now `99zz47_inbox_item_snoozed_at`

The up and down SQL bytes are unchanged from `v0.10.0`. None of the 52 upstream migrations already on this tree under fork names is touched,
and none reappears under its upstream name. A later sync must not reintroduce the upstream filenames under their original prefixes.
Irreversible down files: `99zz04_connected_apps` (drops 7 tables) and `99zz46_issue_view_preference_projects_page` (deletes saved `projects_page` preferences).

## Upstream-merge renumber map and parity checks

CI job `migration-checks` (required through `backend-tests`, on `pull_request`) runs two checks (CHE-6210 A2c):

- **Order.** Runs only when the change adds `server/cmd/migrate/renumber-map.json`: a JSON array of `{"from": "<upstream stem>", "to": "<stem on this tree>"}` in upstream order. It fails when a `to` stem does not sort after every unmapped `up` file (byte order of the file name, as the runner sorts), when the `to` stems leave array order, when a `down` file is missing, or when a stem in this file's registries names no migration. Use a letter-suffix prefix after `999j_`: the numeric suggestion of `scripts/migration-prefix-check.mjs` sorts before it. Run locally: `node scripts/migration-order-check.mjs`.

- **Next prefix after `99zzzz99` (CHE-12621).** The two-digit slots `99zzzz00`–`99zzzz99` are the original range. The next range is `99zzzza0`–`99zzzzz9` (one letter, one digit): a digit sorts before a letter, so `99zzzza0` sorts after `99zzzz99`, and each slot sorts after the one before it. The range ends at `99zzzzz9`; after that a new scheme needs its own decision. `scripts/migration-prefix-check.mjs` suggests slots in this order once a `99zzzz` file exists, warns at 20 or fewer free slots, and fails a PR that needs a slot when none is left. Both checkers fail a prefix that claims `99zzzz` but is not a slot (for example `99zzzz9`, `99zzzz100`, `99zzzzA1`). Shared rules: `scripts/migration-slots.mjs`.
- **Parity.** Runs when the change touches `server/migrations` or this directory. `scripts/migration-parity.sh <base>` applies the tree to an empty database, applies the base commit and then the tree to a second one, and fails on any difference in normalized `pg_dump --schema-only`. When the map exists it also rolls back the `down` files of every stem the change adds over the base (the PR's own migrations, plus the mapped set when the base predates the map), rolls the same stems back on a copy of the base, and lists schema differences between the two (CHE-10205). A base that already holds the mapped stems is not rolled back past them. `scripts/migration-parity.test.sh` covers a clean and a leaking `down` file. Schema parity does not prove data preservation.

## Contract migrations

An up file whose first line is `-- multica:contract snapshot=<t1>[,<t2>] restore=<repo path>` is a contract migration (CHE-7486 N5r). Table names match `^[a-z_][a-z0-9_]*$`; the path is relative and has no `..`. A first line that starts with `-- multica:contract` and does not parse fails the run; it is never treated as "no contract". `server/internal/migrations/testdata/contract-lines.txt` lists valid and invalid lines.

The runner applies a contract file in one transaction: `set_config('multica.contract_attempt', $MULTICA_CONTRACT_ATTEMPT or '', true)`, the file, the ledger row and the `schema_contracts` row (`version`, `attempt_id`, `snapshot_tables`, `restore`, `applied_at`; `attempt_id` is NULL without the variable). The down runs the down file, the ledger delete and the `schema_contracts` delete in one transaction. The runner creates `schema_contracts` beside the ledger table, in the same schema.

Limits, checked before any statement runs:

- A contract file cannot hold `CREATE INDEX CONCURRENTLY` (Postgres refuses it in a transaction). Put its indexes in the next plain migration files.
- A contract file, up or down, cannot hold `BEGIN`, `COMMIT`, `ROLLBACK`, `END`, `ABORT` or `START`; the runner owns the transaction.
- A contract version cannot have a registered condition.

A file without the line runs as before.
