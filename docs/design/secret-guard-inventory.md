# Secret guard source and overlap receipt

## Reproducibility

- Approved plan input: `plan-r2.md`, SHA-256 `44114823b6fdcff5f3f0d84ff6eae048f2cf221887534f6b8d7a50438d48da1e`.
- Repository: default branch `main`.
- Refreshed `origin/main`: `ed2d7d69b90d6d6368a411bcd2fc33761e2f66a5` (2026-12-07).
- Candidate starts at `c5196083134ea5a476124d1914c6a52a8b330775`; refreshed main has seven commits since then. The primary issue, comment, chat, upload, workspace-settings and guard-policy handlers are unchanged; adjacent decision-card, undo and audit paths were reviewed as internal writers.
- Related configuration source: `5ef71f7b09a9a2fee596ec9a33a25115f20f0a92`.
- Existing project review gates: none; the live project description is empty.

## Slice 1 check record

- Outcome: produce a settings/error contract proposal and a reproducible
  source/overlap receipt without runtime feature implementation.
- Check: approved-plan SHA matches; checkout and pinned dotfiles revisions
  match the task inputs; current write, policy, client-reader, and overlap
  surfaces are recorded; the design marks all unproven runtime behavior.
- Pass: every supplied baseline is read and hash-verified, and no new
  consumer or conflicting contract is hidden by the receipt.
- Fail: a baseline differs, a material consumer or contract is missing, or
  any unrun behavior is described as proven.
- Evidence to keep: `plan-r2.md` SHA output, both repository revisions,
  field-search output, source entry points, upstream overlap rows D21/O28,
  and pinned dotfiles scanner/workflow contents.
- Current result: plan SHA and both source revisions match. Field search found
  no new guard readers. Internal-writer completeness, upload ordering, and
  test-first refusal cases are still open; the slice has not passed acceptance.

## Field search

Search command, from the checkout root:

```sh
rg -n 'secret_guard|rule_ids|policy_version|applied_digest' packages apps server/cmd server/internal/handler server/internal/service server/internal/daemon
```

Result: no matches in those paths (repeated at current `main`). Existing compatibility readers were then
searched with `reason_code|error.code|code:` across `packages/core/api/client.ts`,
`apps/mobile`, `server/internal/cli`, and `server/internal/daemon/client.go`;
15 files matched. These are existing error contracts, not secret-guard
consumers. The new `secret_guard` response and settings fields have no current
reader. Add explicit typed handling and an older-client safe fallback in the
later client slice.

## Final-write and policy surfaces

| Surface | Current source entry points found | Boundary requirement |
| --- | --- | --- |
| Issues | `server/internal/handler/issue.go`: quick create, create, update, batch update; `server/internal/service/issue.go`: shared create entries | Scan final changed user-authored fields at the final authorized write boundary; preserve status-only edits and per-item batch outcomes. |
| Comments | `server/internal/handler/comment.go`: `CreateComment`, `UpdateComment`; additional comment creation in issue and decision branches | Cover early decision/veto and internal writers, not only the public handler. |
| Chat | `server/internal/handler/chat.go`: direct send and action branches | Preserve keyed replay identity; scan new submissions before effects. |
| Uploads | `server/internal/handler/file.go:410` (`UploadFile`) | After multipart read and authorization of workspace membership and target ownership, the current path calls quota admission at :631, object storage at :644, then row creation at :662/:672. Thus secret scanning must happen before quota, storage and row creation. The no-workspace avatar path at :726 is separately image-only. |
| Settings/decisions | `server/internal/handler/workspace_delegated_writes_test.go`; decision settings patch contract in built-in `multica-platform` reference `decisions.md` | Reuse governed owner/admin and row-lock/merge path; test null, case variants, task tokens, spoofed actor, and decision patch. |
| Daemon policy | `server/internal/daemon/health.go`; workspace settings consumers in daemon and service | Separate saved policy from applied version/digest; missing required policy fails closed. |
| Managed Git | Approved plan maps `server/internal/daemon/execenv/git.go`, `local_worktree.go`, broker push and guard shim | Independently gate commits/hooks and credentialed broker push; hooks are not broker proof. |

This is an entry-point inventory for the design slice. Internal writers are
classified by origin: issue fields, comment bodies, chat content and upload
text/filename are user supplied; fixed decision cards and audit/status notices
are system generated; mixed decision notifications may copy request reason,
ask, answer or comment text. Mixed writers include `decision_lifecycle.go`
(cancel note), `decision_withdraw.go` (reason plus original ask),
`decision_record.go` (answer-linked reference), `decision_supersede.go`,
`decision_request.go`, `decision_action_discussion.go`, and
`decision_action_revoke.go`. Scan copied user content at the composed final
write boundary. This source classification does not prove runtime coverage.

`UpdateWorkspace` at `server/internal/handler/workspace.go:605` checks
governed `context`, `compact_prompt`, `auto_compact`, `idle_started_guard`,
`wakeups_paused`, and `commit_author_app` before owner-CAS and settings merge
branches. `guard_policy_edit.go` validates and hashes the challenged policy,
rechecks the locked base, writes settings and audit in one transaction, then
publishes. These fields are policy/configuration rather than user prose;
preserve authority and CAS checks while scanning text-bearing fields.

## Fork overlap

At current `main`, `docs/fork/FORK-FEATURES.md` records D21 (shared provider
token redaction) and O28 (fork secret/security scan workflow). The pinned
upstream also has `server/pkg/redact` consumers and
`server/internal/integrations/wecom/progress_secrets.go`; the earlier receipt's
claim that upstream had no `pkg/redact` rules was incorrect. At upstream
`dc4a2877719f4e7d126d354e192f2c0839be86aa`, the exact new policy fields
(`secret_guard`, `rule_ids`, `policy_version`, `applied_digest`) have no
reader. `git diff --stat origin/upstream-main..origin/main -- server/pkg/redact
server/internal/integrations/wecom/progress_secrets.go` shows 7 changed files,
365 insertions and 335 deletions. Both repos have output redaction; neither
search established a shared final API write-boundary guard. D21/O28's short
labels do not mean upstream lacks all redaction code. This proposal adds no
implementation and does not replace output redaction or fallback checks.

At the pinned dotfiles ref, `scripts/secret-scan.sh` runs gitleaks `8.30.1`
over a caller-supplied revision range and downloads a checksum-verified binary
when one is not present. `.github/workflows/secret-scan.yml` invokes it for PR
and `main` push commits. This is a CI fallback after commits exist; it does
not scan API writes, managed local commits, or a credentialed broker push
before the remote write.

## Slice 2 source and search receipts

- Current fork source is `origin/main` at
  `ed2d7d69b90d6d6368a411bcd2fc33761e2f66a5` (2026-12-07); the task branch
  starts at `c5196083134ea5a476124d1914c6a52a8b330775`. The seven intervening
  commits change adjacent decision, undo, and audit paths; the primary final
  write handlers above are unchanged. Dotfiles remain pinned at
  `5ef71f7b09a9a2fee596ec9a33a25115f20f0a92`.
- Search:
  `rg -l -i 'secret_guard|rule_ids|policy_version|applied_digest' packages apps server/cmd server/internal/handler server/internal/service server/internal/daemon -g '!**/*test*' -g '!**/builtin_skills/**'`
  returned 0 files. Existing error-reader search
  `rg -l 'reason_code|error\.code|code:' packages/core/api/client.ts apps/mobile server/internal/cli server/internal/daemon/client.go`
  returned 15 files; none is a secret-guard-specific reader.
- Current public final-write entry points: issues
  `issue.go` (`CreateIssue`, `UpdateIssue`, `BatchUpdateIssues`, plus quick
  create); comments `comment.go` (`CreateComment`, `UpdateComment`, with
  decision-veto/record early branches); chat `chat.go` (`SendChatMessage`,
  with keyed submission/replay delegated into service); uploads `file.go`
  (`UploadFile`). Internal comment/message writers also exist in
  `decision_request.go`, `decision_record.go`, `decision_card_answer.go`,
  `issue_workflow_chain_retry.go`, and other system-owned flows. A full
  classification of those writers and governed settings/decision patch
  callers is still open; guard placement must distinguish user-authored
  content from system-generated content.
- Upstream comparison used local ref `origin/upstream-main` at
  `dc4a2877719f4e7d126d354e192f2c0839be86aa`. The command
  `git grep -n -i -E 'secret_guard|gitleaks|secret-scan|progress_secrets|pkg/redact' origin/upstream-main -- server packages apps .github scripts`
  matched existing output-redaction consumers and WeCom's
  `progress_secrets.go`. The command
  `git diff --stat origin/upstream-main..origin/main -- server/pkg/redact server/internal/integrations/wecom/progress_secrets.go`
  reported 7 files, 365 insertions and 335 deletions. The exact policy-field
  search had no upstream match. This establishes existing related upstream
  mechanisms and a fork delta; it does not prove all upstream callers were
  compared semantically.

## Slice 2 contract tests

- Added `TestUploadTextSecretGuardContract` for a clean authorized markdown
  upload, `TestUploadTextCredentialRefusedBeforeStorage` for a dynamically
  generated content credential, and `TestUploadTextCredentialFilenameRefusedBeforeStorage`
  for filename metadata. Refusals check safe response content, zero stored
  objects and zero attachment rows.
- The test command is
  `cd server && go test ./internal/handler -run 'TestUpload(TextSecretGuardContract|TextCredentialRefusedBeforeStorage|TextCredentialFilenameRefusedBeforeStorage)$' -count=1`.
- Test outcome: the sandbox attempt failed before compilation because the Go
  wrapper could not create its configured job-slot directory. The permitted
  foreground run exited 1: clean upload passed; content refusal returned 200,
  created one row and one object, and did not echo the synthetic value;
  filename refusal returned 200, created one row and one object, and exposed
  the synthetic filename in the response. Both expected refusals are red.
- Settings/decision authority tests, full internal-writer classification,
  quota/storage ordering under refusal, chat replay/race behavior, batch
  per-item behavior, and daemon/broker behavior remain NOT-RUN.

## Verification limits

This receipt records source reads and searches only. No contract test was
added or run, no API or Git runtime behavior was exercised, and no supported
OS is qualified. Those results remain NOT-RUN. The exact internal-writer
search, attachment handler ordering, upstream comparison update, and
test-first authorized-write/refusal cases remain before this slice can be
accepted.

## Slice 2 pre-change test record

- Outcome: add a real API contract case for an authorized clean text upload and
  refusals for recognized synthetic credentials in text and filename, before
  runtime implementation.
- Check: run the handler package's focused upload contract test against the
  normal multipart endpoint and mock object storage, covering the request
  content and filename metadata.
- Pass: the clean upload is stored; both credential uploads return a safe
  `422` with no matched bytes and cause no storage object or attachment row.
- Fail: a credential upload is accepted, leaks matched bytes in the response,
  or has any storage/database effect.
- Evidence to keep: exact test selector, command and output; response status
  and body safety check for content and filename; storage-object and
  attachment-row counts.
- Expected pre-implementation result: refusal case fails because the current
  upload handler has no secret guard. The clean authorized control should pass.

## Slice 3 source-trace and contract delta

- Outcome: classify the principal final-write entry points, policy update
  routes, and direct database writers before adding the filename refusal
  contract. Runtime implementation remains out of scope.
- Check: inspect `issue.go`, `comment.go`, `chat.go`, `file.go`,
  `decision_action_settings_patch.go`, the issue service writers, and direct
  `CreateComment` / `CreateChatMessage` call sites. Repeat the guard-field and
  upstream overlap searches against the refreshed refs.
- Pass: record the user-authored final writers and separate system-generated
  writers; preserve any unclassified writer as an open item. The clean upload
  passes and content/filename refusal cases fail safely before effects.
- Fail: any final writer or policy path is omitted, a candidate test passes
  before implementation without a guard, or a refusal persists an object or
  row.
- Evidence to keep: entry point names and paths, current field-search count,
  upstream ref and result, focused test command/output, and test diff.
- Source trace: issue final writers are `QuickCreateIssue`, `CreateIssue`,
  `UpdateIssue`, and `BatchUpdateIssues` in `handler/issue.go`; creation
  continues through `service/issue.go`, while `service/issue_public.go` owns
  the shared public update. Comment final writes are `CreateComment` and
  `UpdateComment` in `handler/comment.go`; decision/veto branches and
  internal comment creation also occur in `decision_request.go`,
  `decision_record.go`, `decision_card_answer.go`,
  `decision_action_approve.go`, `decision_wait_close.go`,
  `decision_wait_suspend.go`, `decision_batch_card.go`,
  `issue_workflow_chain_retry.go`, and lifecycle notice files. Those
  system-authored comments need origin classification before choosing a
  shared boundary. Chat user sends enter `Handler.SendChatMessage` in
  `handler/chat.go`; preset/decision/action routes also create messages in
  `chat_preset_command.go`, `decision_request.go`, `decision_record.go`,
  `decision_card_answer.go`, `chat_decision_reply.go`, and `incident_response.go`.
  Uploads enter `Handler.UploadFile` in `handler/file.go`; chat attachments
  share that endpoint. Governed settings use `UpdateWorkspace` in
  `workspace.go` and the typed/locked `readSettingsPatch` → `applySettingsPatch`
  → `publishSettingsPatch` path in `decision_action_settings_patch.go`.
  Issue creation through autopilot and system issue routing are not user
  final-write paths and require explicit source classification if included.
- Current evidence: public request handlers and governed settings paths were
  source-located above. The direct-writer scan shows decision and lifecycle
  comment/message creation alongside user-authored writes; origin and field
  classification remains incomplete. The field search returned 0 files, the
  existing error-reader search returned 15, and the upstream grep matched
  existing `pkg/redact` and WeCom files but no exact new policy fields. The
  upstream package diff was 7 files, 365 insertions and 335 deletions.
- The focused test command exited 1. The clean authorized upload passed. Both
  refusal cases failed as expected: each returned 200 and persisted one object
  and row; the filename response included the synthetic filename. `git diff
  --check` passed. No runtime implementation was added. Quota ordering and
  the remaining surface contracts remain NOT-RUN.

## Slice 4 internal-writer and governed-settings trace

- Outcome: classify direct comment/message writer origins and trace the governed workspace settings paths; add a decision-settings refusal contract.
- Check: search direct `CreateComment` / `CreateChatMessage` calls in handler and service code, then read governed settings handlers and decision patch tests.
- Pass: user-supplied and system-generated writes are distinguished; the authorized settings path retains its current authority/locking contract; a refused secret-bearing request has no persisted decision or settings effects.
- Fail: a writer's origin cannot be determined, a setting changes without approval, or a refused secret-bearing request persists effects.
- Evidence to keep: writer paths, request/apply/publish call chain, focused test selector and result, diff check, and remaining NOT-RUN list.

### Slice 5 source trace and direct-chat contract

- Outcome: finish the bounded origin classification for direct handler writers, keep the governed settings/decision call chain explicit, and add an authorized direct-chat control plus credential refusal contract. Runtime guard behavior and UI remain out of scope.
- Check: run the direct writer searches recorded below; inspect mixed-origin helper paths at their transaction/write sites; run the focused handler selectors for comment, chat, upload and settings contracts.
- Pass: member and task-supplied prose are identified at ingress, generated notices are distinguished from copied/quoted content, authorized controls pass, and refusal cases require safe `422` with no write side effects.
- Fail: a request-controlled write is treated as safe solely because its row author is an agent/system, an authorized control fails, or a refusal stores content or effects.
- Evidence to keep: exact searches and source lines, test command and output, response/effect readbacks, and `git diff --check`.

#### Direct writer origin classification

The exact handler/service searches above enumerate the direct generated-query
writers. Source tracing classifies them by the value passed as `Content`, not
by the stored author label:

| Writer paths | Origin of content | Contract boundary |
| --- | --- | --- |
| `comment.go` public create/update; `chat.go` direct member send; `chat_decision_reply.go`; member decision-card answer and veto branches | Request body fields supplied by a member or an authorized task token | Inspect request-authored fields after actor/session/issue authorization and before DB, task enqueue, attachment linking, or decision effects. Replayed keyed chat submissions must retain existing replay identity and must not be re-inspected as a new write. |
| `decision_request.go` ask, source quote/stub, and card message; `decision_record.go` quote and decision-reference message; `decision_veto.go`; `chat_preset_command.go`; task-origin `issue.go` comment branch | Task-authored prose, selected source excerpts, and caller-provided copied text | Trace the task/request field into each insert. Fixed card scaffolding is generated, but interpolated ask text, quote, context, or veto rationale remains untrusted authored content. |
| `decision_withdraw.go`, `decision_lifecycle.go`, `decision_delivery.go`, `decision_action_revoke.go`, `decision_action_approve.go`, `decision_action_discussion.go`, `decision_card_answer.go`, `decision_batch_card.go`, `decision_supersede.go`, `decision_wait_close.go`, `decision_wait_suspend.go`, `decision_veto_notice.go`, `decision_dm_visibility.go`, `chat_decision_reply.go` | System/assistant templates, sometimes interpolated with a member/task reason, decision ask, quote, or prior message | Constant-only notices are generated. Any interpolated prior prose inherits that source's untrusted classification; do not treat `AuthorType=agent` or `SentVia=system/task_token` as proof that all content is generated. |
| `issue_workflow_chain_retry.go`, `run_budget_auto.go`, `run_budget_notice.go`, `weekly_run_guard_auto.go`, `weekly_run_guard_resume.go`, `step_watchdog.go`, `issue_child_done.go`, `ask_loop_back.go`, `ask_repair.go`, `ask_recovery.go`, `issue_handoff_comment.go`, `issue_workflow_entry_gate.go`, `issue_workflow_deferred_switch.go`, `review_round_cap.go`, `loop_breaker.go`, `silence_alert.go`, `idle_started_guard_notice.go`, `idle_started_guard_act.go`, `browser_lease_decision.go`, `member_owned_sweep.go` | Generated workflow/lifecycle text, sometimes copying the triggering comment, task output, or decision reason | Generated literals are system-owned; copied source text retains the originating user/task classification. Recheck copied/interpolated fields at their ingress boundary, not only here. |
| `github_intake_worker.go`, `github_review.go`, `ci_watch_destinations.go`, `plugin_action.go`, `incident_response.go`, `quick_action.go`, `decision_wait_reminder.go`, `agent_decision_brief.go`, `chat_rename.go`, `comment_invocation_notice.go`, `decision_request.go` follow-up branch | External event payload, user-configured command/rename, automation notice, or generated summary | Mixed external and generated values. The authored/external field is untrusted; constant notices remain generated. Keep exact branch-specific source tracking when choosing the later shared guard boundary. |
| Service `task.go`, `runtime_unusable_notice.go`, `chat_wakeup_dispatch.go`, `dm_progress_dispatch.go`, `auto_compact.go` | Task input/output, scheduler notices, wakeup/system dispatch, or compacted transcript | Task input/output and transcript-derived summaries carry prior user/agent content; constant operational notices are generated. Service call sites do not replace the public API boundary for newly submitted user text. |

Classification limit: this receipt resolves origin classes and names the
mixed paths, but does not claim a field-by-field audit of every branch inside
those mixed files. Before implementation chooses a shared writer, it must
review each interpolated value and preserve message/comment identity, source
task, sent-via, kind, decision links, and replay semantics. No internal
system-generated comment/message is rejected merely because its body happens
to match a credential pattern.

#### Exact contract run

Command (from `server/`):

```sh
go test ./internal/handler -run 'Test(SendChatMessageCredentialGuardAuthorizedAndRefusedContract|CommentCredentialGuardAuthorizedAndRefusedContract|SettingsPatchAppliesNamedKeysOnly|SettingsPatchCredentialRefusedBeforeDecisionEffects|UploadTextSecretGuardContract|UploadTextCredentialRefusedBeforeStorage|UploadTextCredentialFilenameRefusedBeforeStorage)$' -count=1
```

Result: the sandbox attempt exited 1 before compilation because the Go wrapper
could not create its configured job-slot directory (read-only filesystem).
The approved foreground rerun compiled and exited 1, as expected before guard
implementation. `TestUploadTextSecretGuardContract` and
`TestSettingsPatchAppliesNamedKeysOnly` passed. The authorized member comment
and chat controls also passed. Refusal assertions failed as follows:

- Comment: HTTP 201, response contained the synthetic value, and the comment
  count increased from 1 to 2.
- Chat: HTTP 201, response did not echo the synthetic value, but user-message
  and task counts increased from 1 to 2 each.
- Text upload: HTTP 200, one attachment row and one storage object.
- Filename upload: HTTP 200, one attachment row and one storage object; the
  response included the synthetic filename.
- Governed decision settings: HTTP 201, response echoed the synthetic value,
  and one decision request/action was stored. The settings value itself stayed
  unchanged in this refused-request setup.

No literal credential fixture is checked into the repository; test values are
constructed at runtime. `git diff --check` passed after editing.

Exact command: `rg -n 'CreateComment\\(|CreateChatMessage\\(' server/internal/handler --glob '!**/*_test.go'`. It returned these direct handler sites (file:line): `issue_workflow_chain_retry.go:267`; `decision_request.go:762,771,785,1011`; `run_budget_auto.go:248,288`; `decision_action_revoke.go:369`; `chat_preset_command.go:79`; `ask_loop_back.go:157`; `decision_record.go:498,511`; `weekly_run_guard_auto.go:112`; `issue_child_done.go:656`; `decision_action_discussion.go:99`; `step_watchdog.go:368`; `ask_repair.go:369`; `github_intake_worker.go:344`; `quick_action.go:907`; `decision_dm_visibility.go:149`; `browser_lease_decision.go:82`; `issue_handoff_comment.go:192`; `decision_wait_reminder.go:105`; `decision_delivery.go:538`; `decision_withdraw.go:246,263`; `github_review.go:223`; `run_budget_notice.go:260`; `decision_lifecycle.go:130,146`; `plugin_action.go:761`; `loop_breaker.go:95`; `decision_veto.go:197`; `ask_recovery.go:224,229`; `decision_wait_close.go:226`; `decision_action_approve.go:875`; `review_round_cap.go:83,148`; `incident_response.go:204,273,300`; `chat_decision_reply.go:122`; `decision_veto_notice.go:123`; `decision_wait_suspend.go:82`; `weekly_run_guard_resume.go:157,318`; `issue.go:4428`; `agent_decision_brief.go:663`; `chat_rename.go:97`; `member_owned_sweep.go:76`; `issue_workflow_entry_gate.go:260`; `decision_supersede.go:255,277`; `comment_invocation_notice.go:85,102`; `ci_watch_destinations.go:208`; `comment.go:1779,2269,2277`; `decision_card_answer.go:239,260,265`; `idle_started_guard_notice.go:124`; `silence_alert.go:113`; `idle_started_guard_act.go:168,382`; `issue_workflow_deferred_switch.go:383`; `decision_batch_card.go:164`.

Service command: `rg -n 'CreateComment\\(|CreateChatMessage\\(' server/internal/service --glob '!**/*_test.go'`. It returned `task.go:3514,3717,4358,9575,9704,11018`; `runtime_unusable_notice.go:32`; `chat_wakeup_dispatch.go:116`; `dm_progress_dispatch.go:242`; and `auto_compact.go:307,353`. This is an exact call-site receipt; the origin classes below describe the source inputs inspected in this slice, while mixed-file branches still need review before selecting a shared enforcement point.

| Origin | Representative writers | Treatment |
| --- | --- | --- |
| Member API | `issue.go` (quick/create/update/batch), `comment.go` (create/update), `chat.go` (send), `chat_decision_reply.go`, `decision_card_answer.go`, `file.go` (upload) | Request fields are final user-controlled writes; guard after authorization and before effects. |
| Agent/task content | `decision_request.go`, `decision_veto.go`, `decision_record.go`, `chat_preset_command.go`, internal `issue.go` branch | Distinguish copied request/task content from fixed templates; preserve author/source task, sent-via, kind, and decision links. |
| Decision-derived copies/notices | `decision_card_answer.go`, `decision_batch_card.go`, `decision_supersede.go`, `decision_action_approve.go`, `decision_action_revoke.go`, `decision_wait_close.go`, `decision_wait_suspend.go`, `decision_veto_notice.go`, `decision_dm_visibility.go`, `decision_delivery.go`, `decision_lifecycle.go`, `ask_loop_back.go`, `ask_recovery.go` | Quotes, snapshots, links and summaries may carry untrusted source text even when row author is `agent`/`assistant`; trace to ingress. |
| Automation/lifecycle | `runtime_unusable_notice.go`, `dm_progress_dispatch.go`, `chat_wakeup_dispatch.go`, `task.go`, `auto_compact.go`, workflow retry/gate/switch, child completion, run-budget, weekly-guard, watchdog, loop-breaker, silence-alert, browser-lease, member-sweep, idle-guard, incident, CI/GitHub, plugin, quick-action and comment-invocation writers | Generated operational text or content routed from another ingress. Keep system notices distinct; mixed files require branch-level classification. |

Governed settings trace:

- Generic `PUT /api/workspaces/{id}` enters `Handler.UpdateWorkspace` in `workspace.go`: actor resolution; machine/passkey refusal for covered fields; narrow Hermes exception; owner-CAS routing; typed validation and protected-setting merge; `UpdateWorkspace`; event publication and daemon notification. Preserve authorization before content inspection.
- Exact branch order in `workspace.go:643-703`: request decode and actor resolution; `refuseMachineCoveredWrite` for context/settings; Hermes exception; raw-field decode; human-only vote receipt; digest-keyed owner-CAS route. The generic settings validator includes `validateGuardPolicySetting` at :723-729, and field-specific values such as `compact_prompt` are decoded/validated before params are assembled. The final generic write, publication, and daemon notification follow the field-specific validation block.
- `ownerCASUpdateWorkspace` (`governed_instruction_owner_cas.go:331-341`) diverts config-sync keys first; otherwise resolves workspace membership and delegates to `governedApply`. Its success path reloads the workspace and publishes the governed update (:344 onward). Owner-CAS context writes are separate from ordinary settings prose. Generic credential refusal here is NOT-RUN.
- `decision_action_settings_patch.go` registers `readSettingsPatch`, `applySettingsPatch`, and `publishSettingsPatch`. Request validation checks target, allowed keys, named-key digests and invariants. Approval reloads/locks settings, rechecks payload/invariants, changes only named keys via `UpdateWorkspace`, and audits in the approval transaction. Post-commit publication notifies daemon caches. Existing tests cover passkey-authorized updates, actor/key refusals, stale/altered payload, and rollback with no effects.
- Exact apply path (`decision_action_settings_patch.go:330-383`): approval transaction reloads the locked target, decodes stored JSON, computes and validates merged named-key result, refuses a `cannot_do` gap, applies only named keys (null deletes), reconciles wakeup pause state, marshals and calls `UpdateWorkspace`; resume settlement and activity audit remain in the same transaction. `TestSettingsPatchAppliesNamedKeysOnly` (:155-193) checks unnamed `delegated_governed_writes` and other keys survive, null deletes only the named key, and digest/audit readbacks match. `TestSettingsPatchMergesObjectKeys` (:195-207) checks an omitted nested `idle_started_guard.statuses` field survives the merge. These are authorized controls, not evidence of credential refusal.
- `guard_policy_edit.go` separately performs passkey challenge, locked read, base digest check, policy update/audit and publication. It edits policy metadata, not user prose.
- Added `TestSettingsPatchCredentialRefusedBeforeDecisionEffects`; expected pre-implementation contract is safe `422`, no stored action, unchanged `compact_prompt`, and no matched-value echo. Existing `TestSettingsPatchAppliesNamedKeysOnly` is the authorized-write control.

Receipts:

- Parent `delivery_stop` metadata lookup returned `key not found`; the latest parent delivery checkpoint says delivery is not stopped and no new owner instruction changes delivery.
- `git diff --check` passed after the contract test addition.
- Focused command: `go test ./internal/handler -run 'Test(SettingsPatchAppliesNamedKeysOnly|SettingsPatchCredentialRefusedBeforeDecisionEffects|UploadTextSecretGuardContract|UploadTextCredentialRefusedBeforeStorage|UploadTextCredentialFilenameRefusedBeforeStorage)$' -count=1`. The sandbox attempt failed before compilation because the managed wrapper could not create its configured job-slot directory (read-only filesystem). The final foreground run compiled and exited 1 as expected: clean upload and authorized named-key settings update passed; content refusal returned HTTP 200 with one attachment row and one stored object; filename refusal returned HTTP 200 with one row and one object and echoed the synthetic filename; settings refusal returned HTTP 201, echoed the synthetic value, and recorded one decision request and one action. No literal test credential is stored in source fixtures.
- Exact field search `rg -n -i 'secret_guard|rule_ids|policy_version|applied_digest' packages apps server/cmd server/internal/handler server/internal/service server/internal/daemon -g '!**/*test*' -g '!**/builtin_skills/**'` returned 0 matches (confirmed by `wc -l`). Exact upstream search `git grep -n -i -E 'secret_guard|gitleaks|secret-scan|progress_secrets|pkg/redact' origin/upstream-main -- server packages apps .github scripts` found existing `pkg/redact` consumers and WeCom `progress_secrets.go`, but not the new policy-field names. The upstream package diff remains 7 files, 365 insertions, 335 deletions.
- NOT-RUN: issue/comment/chat final-write refusal; upload quota/hash/revision no-effect readback; chat replay/race; batch per-item behavior; daemon/broker; supported OS qualification; integrated runtime acceptance. UI remains held pending design approval and its approved merge SHA.

### Current checkpoint delta

- The direct chat authorized/refusal contract was added in
  `server/internal/handler/chat_test.go`; the earlier comment, upload and
  settings contracts remain in their existing test files.
- Exact writer searches and the origin-class table above complete this slice's
  class-level inventory. The field-by-field review of mixed internal branches
  remains a later required trace before implementation.
- Still NOT-RUN: issue create/update refusal and batch item behavior; comment
  update and internal copied-text behavior; upload quota/hash/revision
  zero-effect readback; keyed chat replay, race and attachments; daemon/broker;
  supported OS qualification; integrated runtime acceptance.
- No runtime guard code, UI, design approval, design merge SHA, or PR exists.
  UI remains held until the approved design lock path and merge SHA are
  recorded.

### Slice 6 pre-change contract

- Outcome: add direct issue-title and comment-edit refusal contracts and close
  the field-level source boundary needed for those request paths. No guard
  runtime behavior or UI work.
- Check: trace `UpdateIssue` and `UpdateComment` from request decode through
  authorization, normalization, final write and side effects; run the two new
  selectors with existing authorized controls.
- Pass: an authorized ordinary write persists; a dynamically generated
  credential receives safe 422 with no issue/comment mutation and no matched
  value in the response.
- Fail: a refusal writes, echoes the credential, or an authorized control
  fails.
- Evidence: source lines, test selector, full command/exit status and
  readbacks, `git diff --check`, and remaining NOT-RUN paths.

#### Slice 6 source boundary and result

- `Handler.UpdateIssue` (`server/internal/handler/issue.go:5439`) decodes and
  NUL-normalizes `title` and `description` at :5464-5467, validates actor and
  field authority, then builds `UpdateIssueParams` at :5529 onward. The write
  is committed through `updateIssueAtomically` at :5970. The contract added
  here covers a member-authored title; issue description, create, quick-create,
  and batch items remain separately untested.
- `Handler.UpdateComment` (`server/internal/handler/comment.go:4743`) resolves
  workspace visibility and member authority before decoding the edit, then
  sanitizes `content` at :4810 and rejects empty content at :4815. The strict
  content edit uses a transaction and `qtx.UpdateComment` at :4987; other
  writes use `wakeupWrite` at :5056. The new refusal contract reads the row
  after the request and asserts the original content remains.
- Governed settings already have an authorized named-key control and an
  adjacent-object merge control: `TestSettingsPatchAppliesNamedKeysOnly` and
  `TestSettingsPatchMergesObjectKeys`. This slice adds
  `TestSettingsPatchMergesAutoCompactRunCaps` for the second governed
  object-merge key. It patches only `threshold_tokens_1m` and verifies the
  decision readback digest includes the preserved `dm_run_cap_tokens_1m` and
  `dm_run_cap_tokens_200k` fields. These exercise the decision approval route
  and preserve unnamed settings such as `delegated_governed_writes`.
  The refusal contract checks no decision request/action and unchanged target
  settings. Generic `UpdateWorkspace` owner-CAS and passkey/policy-edit refusal
  details are source-traced. The staged
  `TestSecretGuardUpdateWorkspaceCredentialContract` also exercises the
  generic `UpdateWorkspace` description path and checks both the response and
  stored value; its focused opt-in run returned 200 and persisted the generated
  credential, so refusal remains expected-red. The separate passkey/policy
  edit path remains source-traced only.

The focused command run from `server/`:

```sh
go test ./internal/handler -run 'Test(UpdateIssueCredentialGuardRefusedContract|UpdateCommentCredentialGuardRefusedContract|SettingsPatchAppliesNamedKeysOnly|SettingsPatchMergesObjectKeys|SettingsPatchCredentialRefusedBeforeDecisionEffects|SendChatMessageCredentialGuardAuthorizedAndRefusedContract|CommentCredentialGuardAuthorizedAndRefusedContract|UploadTextSecretGuardContract|UploadTextCredentialRefusedBeforeStorage|UploadTextCredentialFilenameRefusedBeforeStorage)$' -count=1
```

It compiled and exited 1, as expected before guard implementation. Both newly
added refusal cases failed safely as reproductions of the gap: issue update
returned 200 and persisted the synthetic title; comment edit returned 200 and
persisted the synthetic body. Existing chat/comment/upload/settings refusal
cases also remained red with the side effects recorded above. The clean upload
was included as an authorized control.

Authorized controls were run separately:

```sh
go test ./internal/handler -run 'Test(SettingsPatchAppliesNamedKeysOnly|SettingsPatchMergesObjectKeys|UploadTextSecretGuardContract)$' -count=1
```

Result: exit 0 (`ok github.com/multica-ai/multica/server/internal/handler
4.413s`). A later focused run of
`TestUploadTextSecretGuardContract`, `TestSettingsPatchAppliesNamedKeysOnly`
and `TestSettingsPatchMergesAutoCompactRunCaps` also passed (exit 0,
`3.644s`). `git diff --check` exited 0. The first sandbox test attempt exited 1
before compilation because the configured job-slot directory was read-only;
the focused rerun with the permitted managed Go job-slot access produced the
results above.

Adjacent governed `auto_compact` merge check:

```sh
go test ./internal/handler -run '^TestSettingsPatchMergesAutoCompactRunCaps$' -count=1
```

The first sandbox attempt exited 1 before compilation because the managed Go
job-slot directory was read-only. After approved managed-slot access, the
corrected test passed: exit 0, `ok github.com/multica-ai/multica/server/internal/handler 2.150s`.

Remaining NOT-RUN: comment internal copied-text paths; chat races and internal
copied text; upload quota/hash no-effect checks; guard-policy edit;
daemon/broker; supported OS qualification; integrated runtime acceptance.
The direct writer file:line inventory classifies origin families, while
branch-by-branch tracing of interpolated content in mixed internal writers
remains required before implementation. UI remains held until design approval
and an approved merge SHA are recorded.

### Staged issue create/description/batch contracts

`secret_guard_staged_contract_test.go` adds opt-in contracts for issue create,
description update and batch description update. They use generated synthetic
credentials and check for safe 422 responses plus unchanged database state.
Run them with `go test -tags=secretguard_contract ./internal/handler -run
'^TestSecretGuard(IssueCreateCredentialContract|IssueDescriptionAndBatchCredentialContracts)$' -count=1`.
The focused run compiled and exited 1 as expected: create returned 201 and
stored/echoed the synthetic value; description update returned 200 and
persisted it; batch update returned 200 and left it in the description. The
fixture/readback setup was corrected and the final run reproduced these
expected-red outcomes. This did not verify refusal or runtime guard behavior.

### Staged decision request copied-text contract

`TestSecretGuardDecisionRequestCredentialContract` submits a generated
synthetic credential in the structured decision text through the real
`RequestDecision` handler. The expected refusal checks the response and
requires no decision request, internal issue comment, chat message, or inbox
ping. The focused opt-in run exited 1 as expected: the handler returned 201,
echoed the value in the composed decision card, and wrote one of each row.
The fixture is generated by `newSingleCallFixture`; the diagnostics redact the
synthetic marker. This remains future-guard evidence, not runtime acceptance.

### Staged chat keyed-replay contract

`TestSecretGuardChatReplayCredentialContract` first sends ordinary text with a
client message ID, then retries that ID with a generated credential in copied
text. It requires a safe 422 and no new message or task. The focused opt-in run
returned 200, so it is expected-red; the original message/task counts remained
one each and the response did not echo the generated value. This records the
replay path only; concurrent races, attachments and other copied-text origins
remain NOT-RUN.

### Staged decision-intent comment copied-text contract

`TestSecretGuardCommentDecisionIntentCredentialContract` submits a generated
credential in a task-token decision-intent comment while retaining a valid
member target. The opt-in expected refusal checks response redaction and zero
comment, intent and target rows. The focused run returned 201, echoed the
credential, and created one row of each kind. This is expected-red evidence;
the decision-intent route remains unguarded.

### Staged comment copied-text contract

`TestSecretGuardCommentCopiedTextCredentialContract` sends generated
credential-shaped copied text through ordinary `CreateComment`. The focused
opt-in run returned 201, echoed the value in the response and inserted one
comment. Diagnostics contain no generated marker. This is expected-red
evidence, not runtime acceptance.

### Staged chat attachment-name contract

`TestSecretGuardChatAttachmentFilenameCredentialContract` links a member
attachment whose filename contains a generated credential. The focused
opt-in run returned 201, created a user message and task, and linked the
attachment. Diagnostics contain no generated marker. This is expected-red
evidence, not runtime acceptance.

### Staged replacement-upload contract

`TestSecretGuardUploadRevisionCredentialContract` uploads a generated
credential as a replacement for an existing text attachment. The focused
opt-in run returned 200, advanced the attachment row and object counts to two,
and left the original at revision 1. This is expected-red evidence, not
runtime acceptance. Quota and hash no-effect readbacks remain NOT-RUN.

### Run slice 11: refused replacement hash readback

Outcome: extend the staged replacement-upload refusal contract to verify the
original revision's SHA-256 remains unchanged after a credential refusal.

Check: read `attachment.sha256` for the original before and after the refused
replacement through the real `UploadFile` handler.

Pass: the request is safely refused, no new revision or object appears, and
the original stored hash is unchanged. The refusal remains expected-red while
the runtime guard is absent.

Evidence: focused selector and exit, row/object/hash readbacks, diff check and
candidate SHA. Quota accounting remains NOT-RUN.

Result: `go test -tags=secretguard_contract ./internal/handler -run
'^TestSecretGuardUploadRevisionCredentialContract$' -count=1` compiled and
exited 1 as expected. The real handler returned 200, created a second row and
object; the original attachment SHA-256 remained unchanged. Diagnostics
contained no generated credential. Quota accounting remains NOT-RUN.

### Run slice 12: upload refusal before quota admission

Outcome: add an opt-in upload contract that places a generated credential on
the request while storage quota is enforced at zero bytes.

Check: call the real `UploadFile` handler with the quota stub enabled and read
the response, attachment count, storage object count and quota overage record.

Pass: credential refusal returns safe 422 before quota admission, creates no
attachment or object, and records no quota overage. Current behavior is
expected-red; this does not implement the guard.

Evidence: focused test selector and exit, safe diagnostics, effect readbacks,
diff check and candidate SHA. This is one local X99 contract case.

Result: `go test -tags=secretguard_contract ./internal/handler -run
'^TestSecretGuardUploadCredentialRefusedBeforeQuotaContract$' -count=1`
compiled and exited 1 as expected. The real upload handler returned storage
limit 403 before credential refusal; the quota stub observed two calls and
one enforced overage. Attachment count stayed unchanged and no object was
stored. The response contained no generated credential. The contract's safe
422 and zero-quota-call assertions remain unmet; this is expected-red only.

### Run slice 13: guard-policy authority control

Outcome: verify the existing separate guard-policy editor rejects machine
credentials before policy state changes; reuse its current authority test.

Check: run `TestOnlyAnInteractiveOwnerEditsTheGuardPolicy` against the real
challenge and write handlers for task-token and PAT request sources.

Pass: both sources receive 403 and stored policy remains untouched. This
policy DSL is owner-managed configuration; prose scanning is not applied to
its structured rules.

Evidence: focused selector and exit, stored-policy readback, diff check and
candidate SHA.

Result: `go test ./internal/handler -run
'^TestOnlyAnInteractiveOwnerEditsTheGuardPolicy$' -count=1` passed (exit 0).
The test asserts task-token and PAT challenge/write calls return 403 and the
stored policy remains `null`. This confirms the existing machine-credential
authority boundary; no policy edit path was added.

### Staged generic workspace-update contract

`TestSecretGuardUpdateWorkspaceCredentialContract` submits a generated
credential in the workspace description through `Handler.UpdateWorkspace`.
The focused opt-in run returned 200, echoed the value, and persisted it. The
test diagnostics contain no generated marker. This is expected-red evidence;
it does not exercise the separate passkey guard-policy edit path.
