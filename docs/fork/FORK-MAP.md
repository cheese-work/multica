# Multica Fork Map

- Pin date: 2026-12-14 (`4e5461a444` fork `main` vs `05ffe746a8` upstream `main`, 97 commits after `v0.15.0` and including the `0.15.1` release stamp; fork synced in CHE-12848).
- Compact index of active fork surfaces for planning and DM agents. Full row ledger: `FORK-FEATURES.md` and `UPSTREAM-OVERLAP.md`.

## 1. UI Settings Tabs (`packages/views/settings/components/*-tab.tsx`)

| `?tab=` route | Component file | Upstream status | Key fork surfaces |
| --- | --- | --- | --- |
| `profile` | `account-tab.tsx` | upstream | Account profile & deletion |
| `preferences` | `preferences-tab.tsx` | upstream | Editor, chat & issue fold prefs |
| `appearance` | `appearance-tab.tsx` | upstream+fork | Theme gallery & style swatches |
| `notifications` | `notifications-tab.tsx` | upstream+fork | Per-channel notification prefs |
| `shortcuts` | `keyboard-shortcuts-tab.tsx` | upstream | Keyboard shortcuts |
| `voice-input` | `voice-input-tab.tsx` | upstream | Desktop local voice input |
| `personal-background-agents` | `personal-background-agents-tab.tsx` | fork-only | Personal `dm_title`, `quick_actions` picks |
| `tokens` | `tokens-tab.tsx` | upstream | Personal API tokens |
| `passkeys` | `passkeys-tab.tsx` | fork-only | WebAuthn passkeys & approval gate (`C59`) |
| `workspace` | `workspace-tab.tsx` | upstream+fork | `auto-compact`, `app-calls-limit`, `agent-decisions`, `delegated-writes`, `workspace-scheduling`, `pr-merge-status`, `quick-chat-agent` |
| `members` | `members-tab.tsx` | upstream+fork | Roles, seat invites & guest projects |
| `background-agents` | `background-agents-tab.tsx` | fork-only | Workspace `dm_title`, `quick_actions`, `background_agents.routing` + fallback (`D26`/`D27`) |
| `export-privacy` | `export-privacy-tab.tsx` | fork-only | Export privacy modes & retention (`G16`) |
| `billing` | `billing-tab.tsx` | upstream | Flag-gated billing subscriptions |
| `workflows` / `issue-statuses` | `workflows-tab.tsx` / `issue-statuses-tab.tsx` | upstream+fork | Workflow graph, guarded edges, entry gates, lint (`W15`–`W19`, `W25`–`W27`, `W31`–`W32`) |
| `wakeups` | `wakeups-tab.tsx` | fork-only | Scoped wakeup rules & workspace wakeup pause (`W11`, `W23`–`W24`; removed upstream in `MUL-9009`) |
| `provider-breakers` | `provider-breakers-tab.tsx` | fork-only | Provider circuit breakers & admin reset (`D23`) |
| `recovery-claims` | `recovery-claims-tab.tsx` | fork-only | Open recovery claims holding `wait_cap` slots; owner/admin reconcile of stale claims |
| `guard` | `guard-tab.tsx` | fork-only | Tool-guard plugin rules, 7d stats, policy editor, review rules (`W35`) |
| `labels` | `labels-tab.tsx` | upstream | Workspace labels |
| `properties` | `properties-tab.tsx` | upstream | Custom issue properties |
| `quick-actions` | `quick-actions-tab.tsx` | upstream | Issue quick actions |
| `code` | `code-tab.tsx` | upstream+fork | Multi-org GitHub install, review mappings & CI watcher panel (`H01`, `W33`) |
| `channels` | `channels-tab.tsx` | upstream | Lark, Slack, DingTalk, WeCom, Telegram, Weixin channels |
| `mcp` | `mcp-tab.tsx` | upstream | MCP server connections |
| `multica-mcp` | `multica-mcp-tab.tsx` | upstream | Multica MCP gateway, OAuth clients & logs (v0.15.0; routes denied at the deploy router, `D1` CHE-12509) |
| `plugins` | `plugins-tab.tsx` | upstream | Flag-gated plugins |

## 2. Active Fork Backend Subsystems (`server/internal/`)

| Pillar | Fork-only packages & subpackages | Status |
| --- | --- | --- |
| Decisions & Ask Guard | `decisiontx`, `decisionaction`, `askguard`, `system1`, `designguard`, `doopread`, `taskassert` | fork-only (`C06`–`C10`, `C24`–`C30`, `C50`–`C58`, `C74`–`C76`, `G33`) |
| Workflow, Guards & Queue | `guard`, `workflowlint`, `workflowfailover`, `webhookguard`, `agentrolescope`, `reviewindependence`, `intakehold`, `stagequeue`, `queueorder`, `queuerank`, `capabilityrouting`, `mergequeue`, `issuecreatedvia`, `threadrel`, `sourcelink`, `markdownlinks`, `commentguard` | fork-only (`W15`–`W19`, `W25`–`W27`, `W30`, `W32`, `W35`–`W40`, `C78`, `C80`–`C81`, `G05`) |
| GitHub, CI & Sandbox | `cibroker`, `ciwatch`, `ghbudget`, `githubrepo`, `integrations/ghrun`, `daemon/sandbox`, `daemon/broker`, `daemon/egress`, `daemon/readproxy`, `daemon/gatesuite` | fork-only (`H09`–`H17`, `W20`, `W33`, `S01`–`S10`) |
| Run Budget & Governance | `configsync`, `checkpoint`, `passkey`, `secrets`, `browserlease`, `controlplane`, `incident`, `bgagents`, `agentpreset`, `dmnotify`, `pushnotify`, `weblink`, `entitlement` / run-budget service | fork-only (`B01`–`B05`, `C48`–`C49`, `C79`, `D20`, `D26`–`D29`, `G01`–`G09`, `G26`–`G30`) |
| Shared w/ fork extensions | `daemon` (poisoned, stale session, silence watchdog, hostsample, initctx, timeout checkpoint), `handler`/`service` (run budget, dm_progress, chat compact/continue/fork/attention, status history, actual timeline, effective_due), `pkg/redact` | overlaps (`C01`–`C03`, `C14`, `C18`, `C31`, `C35`–`C36`, `C43`, `C46`–`C47`, `C73`, `D01`–`D02`, `D05`–`D06`, `D16`, `D21`–`D22`, `H01`–`H05`, `O17`, `W01`–`W03`, `W10`, `W12`–`W13`, `W21`, `W31`) |

## 3. Fork CLI Command Groups (`server/cmd/multica/`)

- **Fork-only top-level (10):** `audit`, `browser`, `ci-watch`, `decision`, `git` (broker push/PR), `github` (intake, repo create, pr-signers, gate-checks, stack-autolink), `guard` (`log`, `stats`, `plugin`), `provenance`, `system1`, `wakeup-definition`.
- **Shared top-level w/ fork subcommands:**
  - `issue`: `budget`, `follow`/`unfollow`/`follows`/`mute-follow`/`unmute-follow`, `relations`, `human-in-charge`, `close-check`, `review-findings`, `actual-timeline`, `description`, `design-verdict`, `urgent-orphans`, `blocked-on`, `read-page`, `route`, `workflow escalate`
  - `chat`: `attention`, `reply-state`, `unseen`, `continue`, `compact`, `fork`, `rename`, `wakeup`, `count`, `lanes`, `segment`
  - `agent`: `decision`, `preset`, `runtime-skills`, `copy`, `env`
  - `workspace`: `background-agents`, `routing-agent`, `queue-order`, `export-privacy`, `wakeups`, `guard`
  - `workflow`: `lint`, `webhook` | `runtime`: `breaker`, `pause` | `daemon`: `maintenance`, `restart`, `update-schedule` | `config`: `propose` | `attachment`: `history`, `diff`

## 4. Upstream Coverage Summary (`UPSTREAM-OVERLAP.md`)

- **Fork synced:** upstream `main` `05ffe746a8` (`0.15.1` release stamp, CHE-12848; fork `main` pin `4e5461a444`). Prior: `v0.15.0` (`2e230d5e4054`, CHE-12509). Prior: `v0.14.3` (`5258ad93a000`, CHE-11951 / PR #2516).
- **Newly overlapping upstream (since 2026-11-09):** `chat_wakeup` (`C31`, `MUL-9439`/`MUL-10021`), `poisoned` safeguards retirement (`D05`, `MUL-10116`/`MUL-10569`), `redact` secret masking (`D21`, `MUL-10284`), queued `runtime_update` (`D22`, `MUL-9685`), comment/activity folding (`C01`, `#12181`, `#12195`, `#12186`), blocked-mention leader routing & inbox cursor (`C73`, `#12097`, `#12285`), steered attachments (`C35`, `#11948`), Cmd+K (`C22`/`O11`, `#12271`, `#12312`), queued-run agent switch & `--until-pr checks` (`W01`–`W39`, `#12198`, `#12214`).
- **Removed upstream:** `wakeups-tab.tsx` (`MUL-9009`, now fork-only). **Already upstreamed:** `D11` (pricing), `O12` (Go toolchain). **Removed from fork:** `C23`, `G10`–`G14`, `G17`–`G18`, `H07`, `O18`, `O20`, `O25`, `O31`, `X08`, `X10`, `X15` (`G15`, `G19`, `G20` partly removed).
