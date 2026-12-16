# Upstream overlap re-check

Companion to [FORK-FEATURES.md](FORK-FEATURES.md) and [FORK-MAP.md](FORK-MAP.md) (CHE-11644). Re-check of every ledger row against current upstream `main`.

- Refresh 2026-12-16: upstream tag `v0.16.0` at `122478446817690efd8a94fa4af77927ed048be3` merged on this branch; `UPSTREAM_VERSION` moves to `0.16.0`. Delta dispositions: see the v0.15.1 -> v0.16.0 table below.
- Refresh 2026-12-14: upstream `main` `05ffe746a8` (2026-12-14 20:10 ICT, 97 commits after `v0.15.0`; `UPSTREAM_VERSION` moves to `0.15.1` (the `0.15.1` release stamp is in that range)) merged into fork `main` in CHE-12848 to adopt upstream `#12670` (`route_by_instructions` and `#Step` references, MUL-11131). Delta dispositions: see the v0.15.0 -> main (2026-12-14) table below.
- Refresh 2026-12-12: Fork `main` `5f80f2873d5508fb1c5a390c38abdbff0e754421` vs upstream tag **`v0.15.0`** (`2e230d5e40549caa4ccafa71fb444274dfaccfbd`; fork `UPSTREAM_VERSION` updated from `0.14.3` to `0.15.0` in CHE-12509). Delta dispositions: see the v0.14.3 -> v0.15.0 table below.
- Refresh 2026-12-11: Fork `main` `3db26d54b64c035259d1effb9137131babe70b87` (2026-12-11 ICT) vs upstream tag **`v0.14.3`** (`5258ad93a0001852ce81596c5bafcce2adaec56f`; fork `UPSTREAM_VERSION` updated from `0.14.1` to `0.14.3` in CHE-11951).
- Delta `v0.14.1` (`49e38a0be8`) -> `v0.14.3` (`5258ad93a0`) & owner-approved Keep/Drop dispositions (CHE-11951): `C01`, `C73`, `C35`, `C22`/`O11`, `W01`–`W39`, and 10 zero-collision upstream migrations (`99zzzz44..53`, mapped in `server/cmd/migrate/renumber-map.json` after `origin/main` `99zzzz38..43`). Prior pin (`2026-12-07`, `fb2bfe36f1` vs `4f53a9e1e5`) verified rows `C01`–`X16` against `upstream/main`.
- Method: search upstream `main` for the row's code (`git grep`, `git ls-tree upstream/main`, `git log`). A title match alone is never `overlaps` or `upstreamed`; the evidence column names the upstream file, symbol or commit.
- **fork-only**: no upstream code covers the behavior. **overlaps**: upstream covers part; the recommendation says what the fork still adds. **upstreamed**: upstream covers all of it. **removed**: retired from fork `main`.
- **Changed since v0.7.0**: upstream touched the overlapping code after the tag (matters for the reconcile step).
- Confidence `high` = direct file or symbol hit or a directory absent upstream; `medium` = absence search; `low` = one weak signal.

## v0.15.1 -> v0.16.0 Overlap Dispositions (CHE-13155)

| # | Area | Disposition |
| --- | --- | --- |
| 1 | Migrations `820..831` | Renumber to `99zzzza0..a9` and `99zzzzb0..b1` in `server/cmd/migrate/renumber-map.json`; the migration-order regression test verifies the ordered mapping. |
| 2 | Remote CLI login (`#12780`) | Adopt the upstream PKCE-backed, expiring login code flow. Redemption consumes the code, and the handler tests cover single use, verifier mismatch, expiry and post-login retirement. |
| 3 | Lark CLI distribution and warmup (`#12709`, `#12798`) | Adopt the on-demand installer and runtime readiness flow. Installer tests cover checksum mismatch, mirror fallback, host compatibility and path sanitization; handler and UI tests cover capability enforcement and retry states. |
| 4 | Archived agent names (`#12711`) | Adopt release of active-name uniqueness on archive. Handler tests cover name reuse and reject collisions on rename and restore; fork provenance uniqueness remains in place. |
| 5 | Codex persistent effort and bounded sleep (`#12754`); IME Enter/Escape guard (`#12766`) | Adopt upstream Codex and editor changes with their regression tests. |
| 6 | Fork-only behavior | Keep fork-only policy, provenance and migration behavior unless a specific disposition above changes it. This table records the reviewed delta; it does not claim runtime or production verification. |

## v0.15.0 -> upstream main 2026-12-14 Overlap Dispositions (CHE-12848)

| # | Area | Disposition |
| --- | --- | --- |
| 1 | `#12670` `route_by_instructions` and `{{status:key}}` step references | Adopt upstream `Step.RouteByInstructions`, `steprefs.go`, brief and status-map rules. Keep the fork `Edges`, `Entry`, `AdvanceOnCIGreen`, `AutoClose`, `SubWorkflow` and `Routing` (`multica issue route`) fields beside it. An `agent_done` edge still wins in `Definition.NextStatus`, so soft routing cannot bypass a guarded exit. |
| 2 | Hard-gate safety (CHE-12837 finding) | Upstream `NormalizeHandoff` clears `next_status_key` and `back_status_key` when routing is on. The fork refuses a write that sets `route_by_instructions` and also names either status (`routeByInstructionsConflict`, HTTP 400 `invalid_handoff` / `invalid_workflow`, also on the decision-bound write path) so a fixed route is never cleared silently. Regression tests: `issueworkflow/route_by_instructions_hard_gates_test.go`, `handler/issue_workflow_route_hard_gates_test.go`. Loop cap, RGS-1, CHE-584 classes and `intake_hold` live in server code that `#Step` does not touch. |
| 3 | Migrations | Upstream `814..819` renumbered to `99zzzz93..98` (past the fork's `99zzzz82`) in `server/cmd/migrate/renumber-map.json`; the three index migrations are registered in `concurrentIndexCleanups`. Fork `814..819` stay at their numbers. |
| 4 | `HasPendingTaskForIssueAndAgent` (`#12644`) | Adopt upstream `HasUnstartedTaskForIssueAndAgent`; keep the fork `HasPendingTaskForIssueAndAgentAtStep` and related queries. |
| 5 | `issue_snoozed` inbox type (MUL-11141) | Adopt; added to the fork inbox classification test as always-on. |
| 6 | Unclaimed-run handling (`#12688`, `#12707`, MUL-10519, MUL-10597) | Adopt `reconcileUnclaimedRuns`, `followHandoffStep` and `createDirectWorkflowHandoffTask`. The fork's handoff intents settle through `EnqueueWorkflowHandoffRunInTx` (same admission in the intent's transaction); a run parked behind channel media is replaced, not moved. The fork stop-previous-assignee default (CHE-12534) and the CHE-11873 supersede-on-complete rule win: the owner's own run does not rebind its queued duplicates. The edge and route in-transaction moves keep `CancelStaleStepRunsInTx` for agent steps. |
| 7 | Cron DST (`wallClockSchedule`) | Adopt upstream cron(8) behavior; a fixed-time rule fires once in a repeated hour and at the jump for a skipped time. The fork wakeup DST test is updated to match. |
| 8 | Comment routing | Keep the fork `invalid_agent_mentions` refusal and the strict agent-comment wake policy; two upstream outcome tests are adapted (422 for a missing agent, policy off for the implicit squad-leader route). |
| 9 | Search ordering (`activity_at`) | Adopt upstream recency blend; `searchIssueSource` projects `last_activity_at`. |
| 10 | Test guards | `UPSTREAM_ALLOWLIST` gains 6 UI files (`apps/web/app/cli/authorize`, five `packages/views/apps/components`); `route_write_scope_audit_test.go` audits the new `cli-login`, `cli-login-code`, Lark app, inbox snooze and daemon `gc-check` routes; the upstream `ExecDDL` guard lists the 61 fork test files that still send schema changes directly (convert and delist as follow-up). |
| 11 | `AGENTS.md` testing bullet | Intentionally omitted: upstream added one line to `AGENTS.md` (DB-backed test fault-injection scoping, under Testing). Fork `main` `AGENTS.md` is kept unchanged so this branch's net diff does not touch the protected `**/AGENTS.md` path. The fork owner approved the restore on PR #2810. Re-adopt in a follow-up with a scoped protected-path grant. |
| 12 | `avatar_url` agent docs (`references/agents.md`) | Intentionally omitted: upstream changed two lines in `server/internal/service/builtin_skills/multica-platform/references/agents.md` (the `avatar_url` table row and the omitted-defaults sentence: explicit image or `emoji:<glyph>` preserved, omitted creates a pixel robot PNG). The path matches the case-insensitive `**/AGENTS.md` protected-path policy, so fork `main` content is kept and this branch's net diff does not touch it. The fork owner approved this option on PR #2810. Re-adopt in a follow-up with a scoped protected-path grant. |

## v0.14.3 -> v0.15.0 Overlap Dispositions (CHE-12509, 2026-12-12)

Owner-locked dispositions (CHE-12509):

| # | Area | Disposition |
| --- | --- | --- |
| D1 | MCP gateway + OAuth 2.1 (upstream MUL-10911 PAT scopes, `multica-mcp-tab.tsx`) | Merge upstream code; keep fork PAT handling, `G28` fail-closed audit, `G29` task-write scope, `C56` `decision_ask`, `cloud_pat`. Deploy router denies `/mcp`, `/api/mcp`, workspace MCP paths, `/oauth` and OAuth well-known paths (`deploy/cd/router/nginx.conf.template`). |
| D2 | Daemon GC, CoW, sparse and partial clone | Adopt upstream defaults (50 GiB quota, 24h checkout GC, 7d idle chat GC, partial clone); keep fork artifact evaluators, `GCKindBackground`, borrower keep-ref guard, `:(literal)` pathspec, active-task protection (in-process and cross-process `.task_lock` probe). New `POST /gc` and `/storage/clean` require the maintenance token (dry run excepted). |
| D3 | Git identity (`identity.go`, `user_git_identity`) | Adopt upstream with `host` default (new workspaces are created with `host`; upstream writes `bot` in `CreateWorkspace`); keep `ApplyCheckoutIdentityContext`, `commit_author_app`, `S05`–`S07`; raw-token `bot` mode falls back to `host` and `/repo/git-credential` refuses when a push broker is configured. |
| D4 | Desktop | Union of the 5 conflicted `apps/desktop` files only. |
| 5 | PAT scopes (`G35`) | Union: `PATAllowsREST` (empty or `full`), fork `decisions:*` allow-list, upstream `PATAllowsMCPRead`/`PATAllowsMCPWrite`; `scopes` stays `NOT NULL DEFAULT '{}'` and the upstream scopes down migration no longer drops it. |
| 6 | Migrations & ledger pin | Upstream `789..813` renumbered to `99zzzz58..82` in `server/cmd/migrate/renumber-map.json` (free past `99zzzz57`); pin updated to `v0.15.0`. |
| 7 | `FX120` Codex unlisted effort | Upstream `94685c7a71` (`thinking.go`) adopted; `FX120` retired to "Fixed upstream". |
| 8 | `C24` activity, timeline coalescing | `project_changed` recorded once (`project_change_recorded` marker); 15 new upstream actions added to `NEVER_COALESCE` with a contract test. |

## v0.14.1 -> v0.14.3 Overlap Dispositions (CHE-11951, 2026-12-10)

Approved dispositions (CHE-11951):

| # | Area | Approved Disposition |
| --- | --- | --- |
| 1 | `C01` Long-comment auto-fold & activity folding (`#12181`, `#12195`, `#12186`) | Coexist in this sync PR (`autoFoldLongComments` default off; keep `DescriptionDisclosure`/`thread-disclosure.ts`); track any `thread-disclosure.ts` retirement in a separate follow-up PR. |
| 2 | `C73` Mention gate vs leader fallback (`#12097`) & turn-settlement inbox cursor (`#12285`) | Keep fork C73 pre-save 422 gate + adopt upstream `#12097` leader fallback for valid-but-refused mentions and `#12285` `issue_notify_cursor` (`99zzzz51..53`). |
| 3 | `C35` Steered attachments (`#11948`) vs `chat_supplement` | Adopt upstream `#11948` (issue-comment steer) and keep fork `chat_supplement`. |
| 4 | `C22`/`O11` Command Palette Cmd+K (`#12271`, `#12312`) | Adopt upstream Cmd+K upgrades intact while keeping fork `search_fuzzy.go` and `opensearch`. |
| 5 | `W01`–`W39` Queued-run agent switching (`#12198`) & `--until-pr checks` (`#12214`) | Adopt upstream `#12198` and `#12214` while keeping fork-only wakeup/stage-queue rules. |
| 6 | Migrations `99zzzz44..53` & ledger pin | Zero-collision renumbering in `server/cmd/migrate/renumber-map.json` (`99zzzz44..53` free on `origin/main` past `99zzzz38..43`), pin updated to `v0.14.3` (`5258ad93a0001852ce81596c5bafcce2adaec56f`), and disposition table included in PR body. |

## Totals

| Status | Rows |
| --- | --- |
| fork-only | 213 |
| overlaps | 39 |
| upstreamed | 2 |
| removed | 16 |

## Rows

| Row | Status | Upstream refs | Changed since v0.7.0 | Confidence | Evidence |
| --- | --- | --- | --- | --- | --- |
| C01 | overlaps | f896cc483; f1560daff; MUL-8074; c5ef0def75 / MUL-10694; 0788511865 / MUL-10723; ecc09de432 / MUL-10733 | yes | high | Coexist in CHE-11951: upstream comment auto-fold (`c5ef0def75`, `ecc09de432`, default off) and process activity folding (`0788511865`) run alongside fork `description-disclosure.tsx` and `thread-disclosure.ts`; any `thread-disclosure.ts` retirement stays a separate follow-up PR. |
| C02 | overlaps | 4b8873df3 | no | medium | Old overlap ref kept; fork comment.go/cmd_issue.go changes are in shared files; upstream still has the resolve path. |
| C03 | overlaps | 5ed09342a; MUL-7680 | no | high | Upstream has the child_done system rule (server/internal/service/issue_wakeup_system.go, scheduler/jobs_child_done.go, issue_child_done_test.go); fork's issue_child_done.go plus migration 509_stage_completion_wake adds generation receipts and dedupe. |
| C04 | fork-only | - | no | high | No upstream status/ETA/CI/PR-head answer path; upstream github.go issuePullRequestRowToResponse (github.go:232) is only reused by fork comment_status_query.go. |
| C05 | fork-only | - | no | high | No upstream verified DM auth provenance (docs/chat-auth-provenance.md, auth/session.go, migrations 594/595 are fork-only). |
| C06 | fork-only | - | no | high | No upstream decision_intent/decision_request code; only comment_decision_test.go and task_claim_decision* (unrelated claim logic). |
| C07 | fork-only | - | no | high | No upstream decision records, disclaim, veto or class code. |
| C08 | fork-only | - | no | high | No upstream decision delivery worker or cmd_decision CLI. |
| C09 | fork-only | - | no | high | No upstream decision request API or intent reuse. |
| C10 | fork-only | - | no | high | No upstream decision ping unread state; use-realtime-sync.ts exists upstream but has no decision ping handling. |
| C11 | fork-only | - | no | high | No upstream chat_continue/chat_compact_prompt/slash command; upstream chat-input has no /continue. |
| C12 | fork-only | - | no | medium | No upstream auto_compact, chat_usage or chat-context-meter files; upstream 'compact' hits are the responsive useIsCompact hook only. |
| C13 | fork-only | - | no | high | No upstream chat_fork.go or use-chat-fork.ts. |
| C14 | overlaps | 51aa92412; 4389b0f075 | no | medium | Upstream has session-rename-input.tsx (v0.7.0) and chat.go title rename input cap (chatSessionTitleMaxLen); fork adds chat_rename.go and use-chat-rename.ts so rename is not an agent turn. |
| C15 | fork-only | - | no | high | No upstream chat_search.go; upstream chat.go has ListChatMessagesPage but no ?around= window or search endpoint. |
| C16 | fork-only | - | no | medium | Upstream notification_preference.go has only group switches plus a system_notifications toggle; no notification_channel table/handler and no DM reply coalescing. |
| C17 | fork-only | - | no | medium | Upstream chat-page.tsx navigates with replace() (lines 126, 232, 238) and has no history-entry back stack or navIntent; fork chat-page.tsx:136,563 follows real history. |
| C18 | overlaps | a51ab4d551; MUL-4171 | no | high | Upstream has SetChatSessionPinned (queries/chat.sql:258) and archive flow from Chat V2; it has no archived-pin guard and no migration clearing pinned_at on archived rows. |
| C19 | fork-only | - | no | medium | Upstream formats locale time only in chat-thread-list.tsx:49-54 (list rows); no message-time.ts or bubble timestamps. |
| C20 | fork-only | - | no | medium | Upstream has reply annotations for issue comments (core/drafts/reply-annotation.ts, comment-annotation-selection.ts) which the fork reuses; no DM chat annotation components upstream. |
| C21 | fork-only | - | no | medium | Upstream issue-chip.tsx has no refetchOnWindowFocus; fork issue-chip.tsx:70 sets it. |
| C22 | overlaps | #12271; 85d9fc08f6 / MUL-10837 (#12312) | yes | medium | Upstream Cmd+K upgrades (`#12271`, `#12312`) adopted intact; fork keeps `opensearch.xml`, `site-search-tab`, and `cmdk` search-command shortcuts (`issues-shortcuts` / fuzzy search). |
| C23 | removed | - | no | none | Removed from fork main (#215/#236); only removal assertion tests remain. |
| C24 | fork-only | - | no | high | No upstream decisiontx or dmnotify packages; upstream only has comment_decision_test.go and task_claim_decision*. |
| C25 | fork-only | - | no | high | No upstream decision cards, answer receipts or chat_decision_block; upstream chat has no decision handling. |
| C26 | fork-only | - | no | high | No decision_request/decisiontx/needs-you code anywhere in upstream/main server, apps or packages (git grep empty). |
| C27 | fork-only | - | no | high | No decisiontx package or artifact hash check upstream (git grep decisiontx empty). |
| C28 | fork-only | - | no | high | No decision topic/feed/open-asks CLI or handlers upstream (git grep decision_request empty). |
| C29 | fork-only | - | no | high | No decisionaction package or executable decision actions upstream. |
| C30 | fork-only | - | no | medium | No webauthn/passkey code or session generation upstream (git grep webauthn/passkey empty in server and packages). |
| C31 | overlaps | 11179821ff / MUL-9439 (#10770); 147b8ed873 / MUL-10021 (#11415) | yes | high | Upstream added `server/internal/handler/chat_wakeup.go`, `server/internal/service/chat_wakeup.go`, and `server/cmd/multica/cmd_chat_wakeup.go` for chat wakeups on dispatched work and timing edits (`v0.13.0+`); fork keeps issue-event watch rules (`chat_wakeup_condition.go`, `chat_wakeup_dispatch.go`) and `scheduled-wakeups-chip.tsx`. |
| C32 | fork-only | - | no | high | No predecessor DM chain upstream (git grep predecessor/continued_from_session in chat and server empty). |
| C33 | fork-only | - | no | high | No reading-anchor or jump-to-latest code upstream. |
| C34 | fork-only | - | no | medium | Upstream has no chat_compact handler, compaction epoch or compact CLI (only codex compaction tests and chat_pinned_agent.go compact wording). |
| C35 | overlaps | `packages/views/chat/components/chat-queue.tsx`; c81016a077 (#11948) | yes | medium | Adopted upstream `#11948` (issue-comment steer attachments + server steer binding) alongside fork-only `chat_supplement` handler/service and `chat-steer.ts`. |
| C36 | overlaps | `apps/mobile/app/(app)/[workspace]/(tabs)/chat.tsx` | no | low | upstream/main mobile chat.tsx:224,491 handles status "archived" (composer disabled) and server chat_archive_cancel_test.go archives sessions; no statistics dialog, chat usage summary or session pin commands upstream (upstream pins agents: chat_pinned_agent.go). |
| C37 | fork-only | - | no | high | No opensearch descriptor or /api/search/suggestions proxy upstream (git grep opensearch in apps/web empty); upstream search commit fb49f55924 is the Cmd+K command bar, a different surface. |
| C38 | fork-only | - | no | medium | Upstream rich-content.tsx has no viewer-mention or own-comment highlight and no next-mention jump; the only upstream rich-content change since v0.7.0 is icon pass f0c361ebca. |
| C39 | fork-only | - | no | high | No comment_preview endpoint or comment-ID chips upstream; upstream timeline-list.tsx:52 highlightCommentId is an inbox deep-link highlight, not a chip. |
| C40 | fork-only | - | no | medium | Upstream has no status_summary or TriggerThreadContext (git grep empty); reply_instructions.go only offers a thread read command (BuildNewCommentsHint, MUL-7344), not an injected transcript. |
| C41 | fork-only | - | no | high | No plan-revision compare or supersession code upstream (git grep supersession/plan_revision empty); upstream "revision" hits are issue cache revisions. |
| C42 | fork-only | - | no | medium | No media page route or media-page.tsx upstream (git grep media-viewer//media in apps/desktop and apps/web/app empty); upstream attachment-preview-modal is a modal, not a page. |
| C43 | overlaps | MUL-4525 | no | medium | upstream/main handler/admission.go (MUL-4525) and comment.go:85,101 TriggerOutcomes plus self-trigger suppression (comment.go:2329) already gate agent comment wakes; the fork humanask CLI refusal was removed (CHE-3366). Fork admission.go differs by 26+/16- lines. |
| C44 | fork-only | - | no | high | No issue relations endpoint, CLI verb or graph upstream (git grep relations in router and cmd/multica empty). |
| C45 | fork-only | - | no | high | No hierarchy minimap upstream (git grep hierarchy in packages/views/issues finds only unrelated header/source-context files). |
| C46 | overlaps | `packages/views/editor/hooks/use-zoom-canvas.ts` | no | medium | upstream/main has packages/views/editor/mermaid-viewer.tsx and hooks/use-zoom-canvas.ts (wheel/pinch zoom), both present at v0.7.0; no mermaid-orientation, gesture-session or mermaid-theme upstream. |
| C47 | overlaps | `server/internal/handler/project_resource.go` | no | medium | upstream/main project_resource.go:480 already accepts http/https/ssh/git URLs (present at v0.7.0); no project_admission.go or ReasonProjectInactive block upstream. |
| C48 | fork-only | - | no | high | No web_url or weblink package in upstream server/CLI (git grep web_url in server finds only MULTICA_APP_URL handling in cmd_auth.go). |
| C49 | fork-only | - | no | high | No web push, VAPID or push outbox upstream (git grep webpush/vapid empty). |
| C50 | fork-only | - | no | high | No decision_action_proposal.go or decision_proposal_guard.go upstream (ls-tree upstream/main 7397565). |
| C51 | fork-only | - | no | high | server/internal/decisionaction absent upstream/main; no config-change handler or card preview upstream. |
| C52 | fork-only | - | no | high | Action files absent upstream/main (decisionaction package missing). |
| C53 | fork-only | - | no | high | human_in_charge.go and cmd_issue_human_in_charge.go absent upstream/main. |
| C54 | fork-only | - | no | high | No decision_wait_*.go or decision_wake_receipt.go upstream/main. |
| C55 | fork-only | - | no | high | agent_decision*.go and agent-decisions-row.tsx absent upstream/main. |
| C56 | fork-only | - | no | high | decision_ask_mcp.go and decision_ask_api.go absent upstream/main. |
| C57 | fork-only | - | no | high | server/internal/system1 absent upstream/main. |
| C58 | fork-only | - | no | high | No server/internal/passkey upstream/main; no passkey code in packages. |
| C59 | fork-only | - | no | high | passkeys-tab.tsx and passkey_list.go absent upstream/main. |
| C60 | fork-only | - | no | medium | Upstream has server/cmd/maintenance/main.go as a generic job driver; no passkey-recovery path or session_generation.go handler upstream. |
| C61 | fork-only | - | no | high | chat_attention.go and chat_outcome.go absent upstream/main (service and handler). |
| C62 | fork-only | - | no | high | No needs-you-list.tsx or chat attention commands upstream/main. |
| C63 | fork-only | - | no | medium | Upstream mobile chat-drafts-store.ts says v1 does not persist; no packages/core/drafts or draft-persistence.ts upstream/main. |
| C64 | fork-only | - | no | medium | recent-agents.ts absent upstream/main; new-chat-button.tsx exists there with no Recent section; upstream recent-context-store.ts is a different feature. |
| C65 | fork-only | - | no | high | status_history.go, issue_status_history.go and status-history-button.tsx absent upstream/main. |
| C66 | fork-only | - | no | high | issue_actual_timeline.go absent upstream/main (service and handler). |
| C67 | fork-only | - | no | high | graph-core.ts, swimlane-layout.ts and canvas/ absent upstream/main. |
| C68 | fork-only | - | no | medium | search_fuzzy.go and search_fold.go absent upstream/main; absence search only, no commit-level check of upstream search changes. |
| C69 | fork-only | - | no | medium | cmd_chat_unseen.go absent upstream/main; chat.go is shared and exists upstream. |
| C70 | fork-only | - | no | medium | chat_task_authority.go and chat_read_access.go absent upstream/main; chat_history.go is shared. |
| C71 | fork-only | - | no | high | upstream/main has no dm_progress file or migration (0 matches in git ls-tree). |
| C72 | fork-only | - | no | high | dm_progress.go, cmd_issue_follow.go and dm_progress.sql absent from upstream main 7397565 |
| C73 | overlaps | 4fac8d772f; 1354e151e1 (#12097); 58aeb5da84 (#12285) | yes | high | Reconciled in CHE-11951: keep fork C73 pre-save `422 invalid_agent_mentions` gate (`comment_agent_mention_gate.go`), adopt upstream `#12097` squad-leader fallback for post-gate blocked mentions, and adopt `#12285` turn-settlement inbox cursor (`issue_notify_cursor`, `99zzzz51..53`). |
| C74 | fork-only | - | no | high | decision_wake_receipt.go, decision_worker.go and the 943-945 tables absent from upstream main |
| C75 | fork-only | - | no | high | askguard package and ask_guard*.go absent from upstream main |
| C76 | fork-only | - | no | high | system1*.go, ask_waiver.go and the 9995x migrations absent from upstream main |
| C77 | fork-only | - | no | high | issue_effective_due.go absent from upstream main; no effective_due symbol in upstream server code |
| C78 | fork-only | - | no | high | `server/internal/threadrel` absent from upstream/main (`git ls-tree`). |
| C79 | fork-only | - | no | high | `server/internal/dmnotify` absent from upstream/main (`git ls-tree`). |
| C80 | fork-only | - | no | high | `server/internal/markdownlinks` and `server/internal/sourcelink` absent from upstream/main (`git ls-tree`). |
| C81 | fork-only | - | no | high | `server/internal/issuecreatedvia` and `cmd_issue_description.go` / `cmd_issue_read_page.go` / `cmd_attachment_revision.go` / `cmd_chat_count.go` / `cmd_chat_lanes.go` / `cmd_chat_segment.go` absent from upstream/main. |
| C82 | fork-only | - | no | high | `cmd_decision_open_asks.go` and `cmd_audience_flags.go` absent from upstream/main. |
| H01 | overlaps | caeb146ba | no | medium | Upstream GitHub App integration (v0.7.0) has multi-install support and an installation picker, but github.go has no verifyGitHubInstallationOwnership. |
| H02 | overlaps | 0da0b46bb; MUL-7672 | no | high | Upstream has closingIdentifierRe/extractClosingIdentifiers but no code-span stripping, and maybeAutoCompleteIssue has no open-child check. |
| H03 | overlaps | fc4a61570; MUL-7726 | yes | high | Upstream auto-complete resolves custom statuses via resolver.Effective; fork checks literal Done/Cancelled in pr_auto_complete.go so custom done-category states still advance to merged. |
| H04 | overlaps | 0da0b46bb; MUL-7672 | no | medium | Upstream has HTTP DELETE /pull-requests/{prId} (router.go:2166) and exclusion, but cmd_issue.go only lists PRs (no unlink verb). New e7592c57ed "feat(cli): control per-issue PR auto-complete (#10057)" adds --pr-auto-complete on/off and PUT /pr-auto-complete (router.go:2167); per-issue toggle, not unlink or close-link repair. |
| H05 | overlaps | e720fe221; MUL-8135; ecce58986; MUL-5265; 82492f94d6; MUL-8510 | no | medium | Upstream ghsnapshot/refresh.go rechecks decided PRs only when a conflict-wakeup rule watches them (defaultWatchTTL 5m, :45); no hourly sweep. snapshot.go requests check-runs?filter=latest (:124) and, since 82492f94d6, drops cancelled workflow runs replaced by a newer run (fetchSupersededSuites :224) but only with the optional Actions read permission; no per-(name, app) started_at dedupe as in the fork. |
| H06 | fork-only | - | no | high | Upstream has no pr-close-target workflow or script. |
| H07 | removed | - | no | none | Removed from fork main (#154, CHE-972); only the table-drop migration remains. |
| H08 | overlaps | da278c7d4; MUL-8154 | no | medium | Upstream already has POST /api/cli-token with RequireHumanActor, but its login-page.tsx keeps a localStorage-token shortcut. |
| H09 | fork-only | - | no | high | Upstream has no pull_request_review handling, github_review.go or ghsnapshot/reviews.go. |
| H10 | fork-only | - | no | high | Upstream has only the autopilot webhook_delivery, no GitHub signed-delivery store, intake worker, route grants or dispatch halt. |
| H11 | fork-only | - | no | high | Upstream has no pr_event.go, pr_lifecycle.go, cancel_ack.go or task_pr_event.go. |
| H12 | fork-only | - | no | high | github_allowlist*.go and migration 921 absent from upstream main |
| H13 | fork-only | - | no | high | github_dispatch_halt.go and migration 892 absent from upstream main |
| H14 | fork-only | - | no | high | upstream/main has no github_allowlist.go; its handler allowlist hits are the unrelated Composio toolkit allowlist. |
| H15 | fork-only | - | no | high | `server/internal/githubrepo` and `cmd_github_repo_create.go` / `cmd_github_pr_signers.go` / `cmd_github_stack_autolink.go` absent from upstream/main. |
| H16 | fork-only | - | no | high | `server/internal/mergequeue` absent from upstream/main (`git ls-tree`). |
| H17 | fork-only | - | no | high | `server/internal/ciwatch`, `server/internal/cibroker`, and `cmd_ci_watch.go` absent from upstream/main (`git ls-tree`). |
| W01 | overlaps | da1671ca2 / MUL-7420; 0beaeddc0 / MUL-8120; 354243b459 / MUL-8386 | yes | high | upstream/main has server/cmd/multica/cmd_workflow.go with project workflow get/edit verbs on the same workflows API as the fork. |
| W02 | overlaps | da1671ca2 / MUL-7420 | no | medium | Upstream has packages/views/workflows/issue-flow-card.tsx as a read-only card; no issue_workflow_override.go and no --workflow flag in upstream cmd_issue.go (git grep upstream/main). |
| W03 | overlaps | da1671ca2 / MUL-7420 | no | medium | Upstream issue_workflow_entry.go / cmd_issue.go share the status-change workflow handoff; the --no-start preservation is not in upstream. |
| W04 | fork-only | e720fe221 / MUL-8135 | no | medium | upstream/main issue_wakeup_system.go defines only SystemRuleChildDone (no pr_checks_passed) and has no advanceIssueOnCIGreen; its --until-pr condition is a user-created wait, a different mechanism. Old overlap claim not confirmed by code. |
| W05 | fork-only | e720fe221 / MUL-8135 | no | medium | git grep upstream/main finds no pr_merged/pr_checks_*/PRMerged system rules in server/internal; SystemRuleChildDone is the only upstream system rule. Upstream --until-pr (MUL-8135) is a user-created wait condition, not an automatic merge/failure wakeup. |
| W06 | fork-only | 5ed09342a / MUL-7680 | no | medium | Upstream wakeup v2 has per-issue wakeups but no wakeup_definition scope cascade, loadBuiltinWakeup or definition CRUD/preview handlers (git ls-tree upstream/main). |
| W07 | fork-only | - | no | high | No default/local capacity pool code upstream; migration 583_wakeup_default_capacity has no upstream counterpart. |
| W08 | fork-only | - | no | high | No wakeup_aggregate.go or aggregate-cap admission upstream (git ls-tree upstream/main). |
| W09 | fork-only | - | no | medium | No wakeup_active_run.go / deferForActiveRun upstream; upstream wakeup v2 fires without an active-run defer mode. |
| W10 | overlaps | 5ed09342a / MUL-7680 | no | medium | upstream issue_wakeup_system.go:645 pauses a child_done wakeup with wakeupPausedRate; upstream has no resumeRateLimited / ResumeRateLimitedSystemWakeup recovery (no 'resume' in that file). |
| W11 | fork-only | - | no | high | No workspace_wakeups_pause handler, WorkspaceWakeupsPausedShared query or wakeups-paused-banner upstream. |
| W12 | overlaps | 5ed09342a / MUL-7680 | no | medium | upstream has server/internal/service/issue_wakeup_activity.go (recordWakeupActivity) and packages/views/issues/components/wakeup-activity.tsx; fork adds identification fields. Upstream touched these after v0.7.0 only for UI/copy (f0c361ebca, 25086ae73b). |
| W13 | overlaps | 16f0d307dd (#9702); MUL-4525 | no | medium | upstream handler/comment.go has DispatchStatus queued/coalesced/deferred/blocked (line 104) and coalesced_comment_ids; coalescing existed at v0.7.0 (20 'coalesced' hits). comment_self_mention.go is not in upstream. |
| W14 | fork-only | - | no | high | No squad_leader_failure_marker migration or idle-leader failure marker in upstream task.go. |
| W15 | fork-only | - | no | high | Upstream issueworkflow has no edges.go / guards (ParseGuard, FirstMatch) or graph-edit editor; git ls-tree upstream/main shows no such files. |
| W16 | fork-only | - | no | high | No issue_workflow_subworkflow.go or sub-workflow step type upstream. |
| W17 | fork-only | - | no | high | No webhookguard package, workflow webhook endpoint or nonce sweeper upstream. |
| W18 | fork-only | - | no | high | No issue_requested_by handler or migration 689 upstream; handoff-form handler-by-role UI absent. |
| W19 | fork-only | - | no | high | No entry.go / entry-gate code upstream (git ls-tree upstream/main). |
| W20 | fork-only | e720fe221 / MUL-8135 | no | high | Upstream --until-pr conditions exist (issue_wakeup_condition.go) but upstream has no integrations/ghrun package, workflow run/job tables or --until-gh-run flag. |
| W21 | overlaps | 5ed09342a / MUL-7680; #12214; ccf5573527 / MUL-10739 (#12198) | yes | medium | Upstream wakeup v2 (`#12214` `--until-pr checks` count key adopted with fork `#2338` repeat checks) and queued-run agent switching (`#12198`) adopted while keeping fork-only outbox, custom event/condition rules, and stage-queue rules (`W01`–`W39`). |
| W22 | fork-only | - | no | high | No daemon_pause handler or scheduling-pause columns upstream. |
| W23 | fork-only | - | no | high | Listed UI files and `wakeup_activation.go` absent from upstream/main; upstream also removed `wakeups-tab.tsx` in `26fcf3976e` (MUL-9009 #10358). |
| W24 | fork-only | - | no | high | wakeup_definition*.go and migration 946 absent from upstream main |
| W25 | fork-only | - | no | high | edges.go, review_loop_guard.go, checks_enrich.go, issue_workflow_edge_tx.go and task_handoff_tx.go absent from upstream main |
| W26 | fork-only | - | no | high | workflowlint package and issue_workflow_lint.go absent from upstream main |
| W27 | fork-only | - | no | medium | no start_status_key column in upstream issue_workflow.sql; migration 891 absent (absence search) |
| W28 | fork-only | - | no | high | wakeup_skip_unchanged.go absent from upstream main |
| W29 | fork-only | - | no | high | agent_decision_followup.go and migrations 932/933 absent from upstream main |
| W30 | fork-only | - | no | high | stagequeue package, stage_queue.go and migration 935 absent from upstream main |
| W31 | overlaps | da1671ca2 / MUL-7420 | no | medium | Upstream project workflows exist; batch picker, workflow pill and mobile override not found upstream (absence search, no filter or pill match in upstream/main). |
| W32 | fork-only | - | no | high | upstream/main has server/internal/issueworkflow but no server/internal/workflowlint package. |
| W33 | fork-only | - | no | high | upstream/main has no server/internal/ghbudget, no ci_watch migration and no ghsnapshot/stacks.go or ratelimit.go; the ghsnapshot package itself exists upstream (client.go, refresh.go). |
| W34 | fork-only | - | no | high | Fork runtime claim order (`ClaimTaskForRuntime`, `codex_multi_agent.go`) absent from upstream/main. |
| W35 | fork-only | - | no | high | `server/internal/guard`, `cmd_guard*.go`, and `guard-tab.tsx` absent from upstream/main (`git ls-tree`). |
| W36 | fork-only | - | no | high | `server/internal/agentrolescope`, `server/internal/reviewindependence`, and `cmd_issue_close_check.go` / `cmd_issue_review_findings.go` / `cmd_issue_blocked_on.go` / `cmd_issue_workflow_escalate.go` / `cmd_issue_urgent_orphans.go` absent from upstream/main. |
| W37 | fork-only | - | no | high | `server/internal/intakehold` and `cmd_system1.go` absent from upstream/main. |
| W38 | fork-only | - | no | high | `server/internal/capabilityrouting`, `server/internal/queueorder`, `server/internal/queuerank`, and `cmd_workspace_queue_order.go` absent from upstream/main. |
| W39 | fork-only | - | no | high | `server/internal/workflowfailover` and `workspace_workflow_failover.go` absent from upstream/main. |
| W40 | fork-only | - | no | high | `workflow_failover_selector.go`, `workflow_dispatch_decision.go`, `issue_workflow_failover_*.go` and migration `workflow_dispatch_decision` absent from upstream/main (`git ls-tree` and `git grep` at `origin/upstream-main` `73500c3594`: no path or text matching `failover` or `workflow_dispatch_decision`). |
| G01 | fork-only | - | no | high | No governed_instruction_* handlers upstream. |
| G02 | fork-only | - | no | high | No owner CAS digest columns/verbs upstream. |
| G03 | fork-only | - | no | medium | Upstream cmd_squad.go has no byte-exact file/stdin resolveSquadInstructions. |
| G04 | fork-only | - | no | high | No vote-receipt governed write upstream. |
| G05 | fork-only | - | no | high | No required_source_link.go upstream. |
| G06 | fork-only | - | no | high | No protocollint package upstream. |
| G07 | fork-only | - | no | high | No server/internal/checkpoint package upstream. |
| G08 | overlaps | MUL-4525 | no | medium | Upstream v0.7.0 and main already have ErrDuplicatePendingTask in service/task.go and handling in handler/comment.go. |
| G09 | fork-only | - | no | high | git grep -i ProviderHold upstream/main -- server returns nothing. |
| G10 | removed | - | no | none | Removed from fork main (CHE-2760, 1cb8be9138 / 3e244342c9). |
| G11 | removed | - | no | none | Removed from fork main (CHE-2760, 1cb8be9138 / 3e244342c9). |
| G12 | removed | - | no | none | Removed from fork main (CHE-2760, 3e244342c9). |
| G13 | removed | - | no | none | Removed from fork main (CHE-2760, 1cb8be9138 / 3e244342c9). |
| G14 | removed | - | no | none | Removed from fork main (CHE-2760, 45778e7d9f). |
| G15 | fork-only | - | no | high | Partly removed (CHE-2760 deleted `governance_case_audit.go`); surviving provenance export files have no upstream counterpart. |
| G16 | fork-only | - | no | high | Upstream has no workspace_export_privacy handler or export-privacy settings tab. |
| G17 | removed | - | no | none | Removed from fork main (CHE-2760, 3e244342c9 / 45778e7d9f). |
| G18 | removed | - | no | none | Removed from fork main (CHE-2760, 1cb8be9138 / 3e244342c9). |
| G19 | fork-only | - | no | high | Partly removed (CHE-2760 deleted `squad_jev_*`); surviving `run_gate_report` shadow ledger has no upstream counterpart. |
| G20 | fork-only | - | no | high | Partly removed (CHE-2761 deleted Jev settings UI and `governance_config.go`); `settings-page.tsx` survives. |
| G21 | fork-only | - | no | high | Upstream has no daemon maintenance command, agent env patch handler or maintenance.go. |
| G22 | fork-only | - | no | high | Upstream has no pkg/credentialexec boundary. |
| G23 | fork-only | - | no | medium | Upstream does have `server/internal/handler/squad_briefing.go` (MUL-8145, #9415, adds `leaderWorkflow` and `squad_workflow_status_contract_test.go`). The fork keeps its own additions on top (reconciliation keying, stage queue, done/in_review outcomes) and takes upstream's workflow-aware owner responsibility 6 (CHE-9575). Not taken: MUL-8145's daemon-side runtime-brief half (`HasProjectWorkflow`, `LegacyRuntimeRules`, capability advertisement), so a fork claim always uses the legacy-daemon wording. runtime_config_sections.go does exist upstream (also at the old pin) but carries different child-completion text (see O17). |
| G24 | fork-only | - | no | medium | Upstream has no decisiontx package or governed CAS CLI path. |
| G25 | fork-only | - | no | high | Removal record row; documents deleted fork-only Jev/governance code, nothing to compare upstream. |
| G26 | fork-only | - | no | high | decisionaction package and decision_action_*.go absent from upstream main; the locking change edits upstream skill.go but adds no upstream feature |
| G27 | fork-only | - | no | high | governed_instruction_receipt.go and migration 925 absent from upstream main |
| G28 | fork-only | - | no | high | audit.go, workspace_audit_event.sql and migration 900 absent from upstream main |
| G29 | fork-only | - | no | high | task_token_write_scope*.go absent from upstream main |
| G30 | fork-only | - | no | high | configsync package, config_sync.go and migration 897 absent from upstream main |
| G31 | fork-only | - | no | high | routing_agent.go, workspace_routing_agent.go, and background-agents-tab.tsx absent from upstream/main. |
| G32 | fork-only | - | no | high | `server/internal/daemon/timeout_checkpoint.go` absent from upstream/main. |
| G33 | fork-only | - | no | high | `server/internal/designguard`, `server/internal/doopread`, `server/internal/taskassert`, and `cmd_issue_design_verdict.go` absent from upstream/main. |
| G34 | fork-only | - | no | high | `cmd_audit.go` and `cmd_config_propose.go` absent from upstream/main. |
| G35 | overlaps | MUL-10911 (`server/internal/auth` PAT scopes, `personal_access_token.workspace_id`) | yes | high | Upstream v0.15.0 adds `mcp:*`/`full` PAT scopes and `workspace_id`; fork adds `decisions:*` scopes, `scopes NOT NULL`, decision-route allow-list and daemon refusal (`server/internal/middleware/pat_scope_union_test.go`). |
| D01 | overlaps | 191c782d60; MUL-7988 | no | medium | upstream/main server/cmd/multica/cmd_daemon_profile_lock.go acquireDaemonProfileLock (flock, daemon.lock) from 191c782d60 MUL-7988; fork also has daemon/instance_lock.go (acquireDaemonInstanceLock, WaitForInstanceRelease) not upstream. |
| D02 | overlaps | fcd13aece9; MUL-2100 | no | medium | upstream/main daemon/auto_update.go (fcd13aece9 MUL-2100, in v0.7.0) auto-updates the CLI when idle; no handler/daemon_update.go or scripts/build-daemon-binaries.sh upstream. |
| D03 | fork-only | - | no | medium | Upstream hermes_home.go already strips the Hermes memory provider (disableHermesMemoryProvider :805, call :694) and hermes_memory.go has mountHermesMemories, but there is no per-agent opt-in to keep external memory (fork HermesExternalMemoryEnv=inherit not found upstream). Hermes commit 50aea8fae5 "MUL-8548: fix(hermes): preserve dependency environments across turns (#9866)" does not touch memory. |
| D04 | fork-only | - | no | medium | Upstream codex.go has only catalog refresh retry backoff (codexCatalogRetryBackoff, line 119); no state-runtime SQLite-init retry, codex_model_catalog.go or codex_resume_multi_agent.go upstream (ls-tree). Upstream codex_multi_agent.go config is a different mechanism. |
| D05 | overlaps | 29095c2866 / MUL-10116 (#11536); 6db5101ffa / MUL-10569 (#11982) | yes | high | Upstream added `server/internal/daemon/poisoned.go` to retire Claude sessions after safeguards/content-filter refusals; fork keeps `antigravity_mcp.go` and poisoned-executor retirement. |
| D06 | overlaps | 53c0088f1; ebc7c4696; MUL-7847 | no | medium | Upstream has provider-failure classification/retry (old refs); no RecordProviderFailureRecovery reservation, ReasonDispatchBlocked or retry-pending coordination in upstream service/task.go. |
| D07 | fork-only | - | no | high | No daemon_leader_session.go or oversized-leader-session fresh start upstream. |
| D08 | fork-only | - | no | high | No duplicate_delivery.go or repeat-delivery guard in upstream daemon. |
| D09 | fork-only | - | no | medium | Upstream has no claimed_model column or ClaimedModel field (git grep upstream/main -- server empty). Old ref 482ec69c1 (MUL-7969) is claim-decision metrics in task_claim_decision.go, a different feature. |
| D10 | fork-only | - | no | high | No cmd_agent_runtime_skills.go / runtime-target setting verb upstream. |
| D11 | upstreamed | ba30324e10 | yes | medium | Upstream v0.7.0 metrics/pricing.go and packages/core/runtimes/pricing.ts already price GPT-6 Sol/Luna Hermes/Codex models (ba30324e10). |
| D12 | fork-only | - | no | high | No bounded inbox-acceptance wait in upstream integrations/wecom/relay_outbound.go. |
| D13 | fork-only | - | no | high | No daemon_stale_session.go / idle-past-cache-TTL resume skip upstream. |
| D14 | fork-only | - | no | high | No provider_failure_guard.go or reservation schema upstream. |
| D15 | fork-only | - | no | high | No silence_watchdog.go / silence-alert endpoint upstream. |
| D16 | overlaps | - | no | medium | Upstream cmd_runtime.go has a version-based `runtime update --target-version` flow; no update_freeze.go or commit-based runtime update status. |
| D17 | fork-only | - | no | high | No hostsample.go or ops snapshot sampler upstream. |
| D18 | fork-only | - | no | high | No recovery_claim.go upstream. |
| D19 | fork-only | - | no | high | No idle_started_guard files upstream. |
| D20 | fork-only | - | no | high | No agentpreset package or preset API upstream. |
| D21 | overlaps | b385c8c5e1 (#11143); 0c5ee1f07d / MUL-10284 (#11669) | yes | high | Upstream added `server/pkg/redact/redact.go` and `packages/views/common/task-transcript/redact.ts` masking Multica tokens and base64 secrets; fork keeps `provider-rules.json` shared provider rules. |
| D22 | overlaps | 3b45118618 / MUL-9685 (#11034) | yes | high | Upstream added `server/internal/handler/runtime_update.go` queuing CLI updates while busy; fork keeps `cli/progress.go`, `daemon/update_progress.go`, install-script progress bars, and Runtimes progress UI. |
| D23 | fork-only | - | no | high | upstream/main has no provider_breaker files in server/internal/service or server/internal/handler and no provider-breaker migration. |
| D24 | fork-only | - | no | high | upstream/main has no harness_profile.go in service, handler or daemon/execenv, and no managedHarnessProfile. |
| D25 | fork-only | - | no | high | upstream/main has no server/internal/daemon/initctx package. |
| D26 | fork-only | - | no | high | bgagents package, background_task.go and migration 947 absent from upstream main |
| D27 | fork-only | - | no | high | `background-agents-tab.tsx`, `personal-background-agents-tab.tsx`, and `cmd_background_agents.go` absent from upstream/main. |
| D28 | fork-only | - | no | high | `server/internal/browserlease` and `cmd_browser.go` absent from upstream/main (`git ls-tree`). |
| D29 | fork-only | - | no | high | `server/internal/agentpreset`, `server/internal/controlplane`, `server/internal/incident`, and `server/internal/secrets` absent from upstream/main (`cloudruntime` deleted in `1fe02b80b`, MUL-10482). |
| D30 | fork-only | - | no | high | `cmd_daemon_restart_supervisor.go`, `cmd_daemon_update_schedule.go`, and `cmd_scheduling_pause.go` absent from upstream/main. |
| B01 | fork-only | - | no | high | upstream/main has no run_budget_* service/handler files and no run-budget migration; only unrelated image/media budget tests. |
| B02 | fork-only | - | no | high | upstream/main has no run_budget_snapshot/raise/notice files or CLI 'issue budget' verb. |
| B03 | fork-only | - | no | high | upstream/main has no budget recovery, top-up or server-origin decision code (no dispatch/recovery.go budget caller marker, no run_budget_decision.go). |
| B04 | fork-only | - | no | high | upstream/main has no server/internal/decisionaction package, run_budget_refusal.go or issue.run_budget action types. |
| B05 | fork-only | - | no | high | upstream/main has no issue_run_budget_request.go, cmd_issue_budget.go or cmd_decision_propose.go. |
| S01 | overlaps | - | no | medium | Upstream has IsolatedGitMetadata (repocache/cache.go:752-758, unchanged since v0.7.0) and custom runtime `--fixed-args` profiles, but no `daemon/sandbox`, `restricted_home.go`, `run_policy.go` scoped `daemon_sandbox`/`scoped_sandbox_ack`, `cmd_runtime_profile_sandbox.go`, `run_capability_grant`, `bwrap`, or netns. |
| S02 | fork-only | - | no | high | No egress package, bridge or netns code upstream. |
| S03 | fork-only | - | no | high | No broker, readproxy or elevated checkout upstream. |
| S04 | fork-only | - | no | high | Upstream has no taint code (no issue_taint queries, no taint tables). |
| S05 | fork-only | - | no | high | upstream/main has no `server/internal/daemon/broker` package, no `serverTokenSource`/`github_daemon_token.go`, no `repocache` task-bound remote auth, and no `multica git` push/pr verbs (`git ls-tree upstream/main`); nothing comparable. |
| S06 | fork-only | - | no | high | upstream/main has no `server/internal/daemon/broker` package, no unpinned 403 mutation guard, and no atomic first-checkout pin or fence serialization (`git ls-tree upstream/main`). |
| S07 | fork-only | - | no | high | upstream/main has no `server/internal/daemon/broker` package, so no pre-checkout read-token mint, task-derived `LaunchAuthority`, `--gh-args` selector, or TLS smart-HTTP `gatesuite` bwrap contract. |
| S08 | fork-only | - | no | high | upstream/main has no server/internal/daemon/readproxy package. |
| S09 | fork-only | - | no | high | upstream/main has no elevated_read_filter.go in server/internal/handler. |
| S10 | fork-only | - | no | high | upstream/main claude.go passes --disallowedTools AskUserQuestion only (no WebSearch or WebFetch); upstream has no daemon/gatesuite or sandbox/gateprobe package. |
| O01 | fork-only | - | no | high | Upstream CI has no turbo concurrency cap and test-go.sh has no -p 1 / shared-Postgres serialization. |
| O02 | fork-only | - | no | high | Upstream apps/web/next.config.ts lacks experimental.cpus, webpackMemoryOptimizations, webpackBuildWorker and the memory cache. |
| O03 | fork-only | - | no | high | Upstream has no cd-*.yml workflows and no deploy/cd; only deploy/helm. |
| O04 | fork-only | - | no | high | Upstream has no deploy/cd directory and no cd-*.yml workflows. No quiescence.mjs upstream. |
| O05 | fork-only | - | no | high | Upstream has no deploy/cd directory and no cd-*.yml workflows. No docker-compose.ab.yml or router.sh upstream. |
| O06 | fork-only | - | no | high | Upstream has no deploy/cd directory and no cd-*.yml workflows. |
| O07 | fork-only | - | no | high | Upstream has no deploy/cd directory and no cd-*.yml workflows. |
| O08 | fork-only | - | no | high | deploy/cd/release-packet.mjs:86-109 KNOWN_LEDGER_RENAMES maps fork migrations 614/622/630/653; no such file upstream. |
| O09 | fork-only | - | no | high | Upstream has no deploy/cd directory and no cd-*.yml workflows. |
| O10 | fork-only | b90696903d | yes | high | server/internal/testutil/nodb.go ExitWithoutDatabase fails when CI=true/1 and skips locally (used at integration_test.go:54,58, handler_test.go:58,62, commentguard/lock_test.go:33,37). Upstream TestMain always os.Exit(0) on no DB. Upstream gained testutil/isolated_db.go (b90696903d), unrelated. |
| O11 | fork-only | 7c186016a5; fb49f55924; #12271; 85d9fc08f6 (#12312) | yes | medium | `description-disclosure.tsx` and `e2e/issue-content-disclosure.spec.ts` stay fork-only (`C01` coexistence); upstream `search-command.tsx` / Cmd+K upgrades (`#12271`, `#12312`) adopted intact with `IssueShortcuts` guarded outside workspace/nav context. |
| O12 | upstreamed | ca593b3103; 3bacc41f84; ce5a2ba472 | yes | high | v0.7.0 go.mod already had go 1.26.9 and x/net v0.60.0; upstream main has x/net v0.62.0 and CI toolchain 1.27.3 (ce5a2ba472, #9420). Fork HEAD also has x/net v0.62.0. |
| O13 | fork-only | - | no | high | scripts/paired-replay.mjs imports only node builtins; no equivalent upstream script. |
| O14 | fork-only | - | no | high | Upstream only has server_version (server/internal/config/config.go:103-108); no server_build/server_commit field and no server/pkg/buildinfo. Fork adds config.go:105-110,149-154, buildinfo/version.go and release-stamp.sh (used by cd-qualification.yml:173,200 and release.yml:86). |
| O15 | fork-only | - | no | high | Upstream changelog page is static; PULL_REQUEST_TEMPLATE.md only has 'Closes #'. No fork-changelog generation upstream. |
| O16 | fork-only | - | no | medium | provider_failure_guard.go does not exist upstream; upstream has only task.go cooldown for a blip (different). Queries FindLatestScheduledAutopilotTaskForTrigger and FindLatestRecurringWakeupTask are fork-only. |
| O17 | overlaps | 90a88519df; a008d893dd; ef690be010 (#11663) | yes | high | Upstream has the multica-platform builtin skill, `issues.md`, and `runtime_config_sections.go` (split brief under 24 KB in `ef690be010`); fork keeps the `A sub-issue closes itself` status rule and seven extra skill references. |
| O18 | removed | - | no | none | `.planning/` workspace artifact was removed in public-fork cleanup (CHE-9778). |
| O19 | fork-only | - | no | high | Fork scripts/dev-env.sh adds --gc (gc_requested) so startup only reports stale environments; upstream runs cmd_gc --auto on startup. File differs by 19 insertions/5 deletions against upstream/main. |
| O20 | removed | - | no | none | `merge_group` triggers and `hasGreenMergeGroup` reuse were removed (CHE-11344); `ci.yml` and `scripts/ci-scope.mjs` now run full-scope CI on `push` to `main` like upstream `ci-scope.mjs`. |
| O21 | fork-only | - | no | high | Upstream has no deploy/cd directory and no cd-*.yml workflows. |
| O22 | fork-only | - | no | high | ci.yml:48-67 migration-prefix-check job and scripts/migration-prefix-check.mjs; no upstream equivalent. |
| O23 | fork-only | - | no | high | No fork-sync-guard script or workflow upstream. |
| O24 | fork-only | - | no | high | Upstream only has the 'Closes #' PR template line; no security-gate or pr-guards. |
| O25 | removed | - | no | none | warning-budget job and scripts/warning-budget.mjs were deleted (CHE-9821); no fork delta remains. |
| O26 | fork-only | 6af2268bd9 | no | medium | Upstream has playwright.perf.config.ts, a typing perf scenario (6af2268bd9, MUL-7227) and ui-performance.yml but no page-load baseline; fork adds desktop/phone projects and page-load-report. |
| O27 | overlaps | f0c361ebca; 7c186016a5; 354243b459; bb3747186e | yes | medium | Upstream has the multica-platform skill (8 references) and a static changelog page with hardcoded CHANGELOG_URL in help-links.ts; no FORK-FEATURES.md ledger. |
| O28 | fork-only | - | no | high | upstream/main .github has no secret-scan, security-weekly or CODEOWNERS file and no gitleaks entry. |
| O29 | fork-only | - | no | medium | upstream/main has ci.yml with its own actions/cache steps but no cache-maintenance.yml, main-build.yml, pr-guards.yml or RUNNER-ROUTING.md. |
| O30 | fork-only | - | no | high | upstream/main has no mirror-upstream-main workflow, upstream-pr-watch script or deploy/upstream-watch. |
| O31 | removed | - | no | none | `queue-watch.yml`, `merge-queue-dequeue-report.yml`, and `merge-queue-stale-cancel.yml` were retired (CHE-11344); `cd-queue-alarm` is hosted inside `.github/workflows/cd-freshness-watch.yml`. |
| O32 | fork-only | - | no | high | upstream/main has no cd-freshness-watch, cd-live-revision or cd-evidence workflow and no deploy/cd directory content for them. |
| O33 | fork-only | - | no | medium | Upstream has e2e/perf and playwright.perf.config.ts (shared); chip-stability, scroll-stability and scroll-anchor files absent upstream/main. |
| O34 | fork-only | - | no | high | pr-main-sync and tier2-merge-card scripts absent from upstream main |
| O35 | fork-only | - | no | high | brief-replay and ux-explorer-negative-authz scripts absent from upstream main |
| O36 | fork-only | - | no | medium | Dockerfile.docs, docs-image.yml and docs-url.ts absent from upstream main; upstream has apps/docs content but no instance /docs serving (absence search) |
| X01 | fork-only | - | no | high | Design/docs-only files (design/dm-decision-quote-cards); path absent on upstream/main. |
| X02 | fork-only | - | no | high | Design/docs-only files (design/dm-stats-archive-menu); path absent on upstream/main. |
| X03 | fork-only | - | no | high | Design/docs-only files (docs/designs/dm-search-notifications-push.md); path absent on upstream/main. |
| X04 | fork-only | - | no | high | Design/docs-only files (design/bare-key-chip-stability); path absent on upstream/main. |
| X05 | fork-only | - | no | high | Design/docs-only files (design/dm-wakeup-chip); path absent on upstream/main. |
| X06 | fork-only | - | no | high | Design/docs-only files (design/run-mode-chip); path absent on upstream/main. |
| X07 | fork-only | - | no | high | Design/docs-only files (design/dm-progress); path absent on upstream/main. |
| X08 | removed | - | no | none | `design/issue-sidebar-compact` was removed in public-fork cleanup (CHE-9778). |
| X09 | fork-only | - | no | high | Design/docs-only files (design/timeline-views); path absent on upstream/main. |
| X10 | removed | - | no | none | `design/decision-card-fold` was removed in public-fork cleanup (CHE-9778). |
| X11 | fork-only | - | no | high | Design/docs-only files (design/workflow-lint-ui); path absent on upstream/main. |
| X12 | fork-only | - | no | high | Design/docs-only files (design/delegated-governed-writes); path absent on upstream/main. |
| X13 | fork-only | - | no | high | Design/docs-only files (docs/designs); path absent on upstream/main. |
| X14 | fork-only | - | no | high | Design/docs-only files (docs/designs); path absent on upstream/main. |
| X15 | removed | - | no | none | `.plans/` was removed in public-fork cleanup (CHE-9778). |
| X16 | fork-only | - | no | high | design/dm-attention/approved absent from upstream main |

## `commit_author_app` to broker-routed bot mode (CHE-12618)

`settings.commit_author_app` is retired in favor of upstream Managed Bot mode, routed through the push broker (CHE-12616). Until the legacy code is removed (CHE-12619) the daemon maps the flag at read time. No stored setting changes, so rollback is one setting flip.

| Legacy state | Effective mode | Commit identity | Credentials |
| --- | --- | --- | --- |
| `commit_author_app` absent or `false` | unchanged (`agent_git_identity_mode`) | unchanged | unchanged |
| `true`, daemon with server-minted tokens, GitHub enabled | `bot`, broker-routed (also when `agent_git_identity_mode` is `host`) | author `<agent> (Multica)`, committer `<app>[bot]`, triggerer `Co-authored-by` trailer, signing off. The bot name and email come from the task claim, which the server now fills for legacy workspaces | push broker only; no credential helper, `pushurl` or `GH_TOKEN` |
| `true`, claim without a bot identity | checkout refused (500) | none | none (fails closed, as the legacy mint failure did) |
| `true`, local token source or no broker | `host` | unchanged (legacy did nothing here) | unchanged |
| `true`, `github_enabled=false` | `host`, legacy path | App identity minted by the legacy path, as before | unchanged |
| `true` and `agent_git_identity_mode=bot` | `bot` | bot identity; the legacy path no longer overwrites it | push broker only |

Behavior differences to expect: the author is now `<agent> (Multica)` instead of the App name, and a `Co-authored-by` trailer names the triggerer. Rollback: set `commit_author_app=false` (and `agent_git_identity_mode=host`).
