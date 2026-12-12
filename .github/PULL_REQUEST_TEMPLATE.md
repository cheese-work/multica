## Problem

<!-- What is the concrete problem, who is affected, and why does it matter? This PR is public: describe what a reader can verify from the code and the product, and leave out business and security-sensitive context (see AGENTS.md#public-repository-writing). -->

## Goal

<!-- What should be true after this change? State the intended outcome. -->

## Proposal

<!-- Explain the high-level design and why it achieves the goal. Make it understandable to a reader without much project background. Keep implementation details to a minimum. -->

## Alternatives (optional)

<!-- If useful, briefly describe other approaches and why you did not choose them. -->

## Related Issue

<!-- Link the issue this PR addresses. If no issue exists, consider creating one first.
     Replace the line below with exactly one disposition, using the issue's full
     key (e.g. CHE-123), not a bare `#number`:
     - Full delivery of the issue's acceptance criteria: Closes CHE-123
     - Partial delivery, a stack layer, or a broader parent: Refs CHE-123, plus a
       note on the remaining scope and which PR is intended to actually close it.
     This section must contain no other line starting with Closes/Fixes/Resolves/Refs. -->

REPLACE-THIS-LINE-WITH-YOUR-DISPOSITION

## Changelog

<!-- Replace the line below with one sentence a user notices, in English, plain text,
     at most 140 characters (a longer line fails the PR check). It publishes as this
     PR's entry on /changelog. Keep the line verbatim, like Closes/Refs. A PR
     without a valid line is hidden from /changelog; the placeholder below counts
     as missing.
     The section follows the title type (feat, fix, perf); override it with
     Changelog(feat|fix|perf): <sentence>.
     Good:
       Changelog: Issue lists now open instantly in large workspaces.
       Changelog: none
       Changelog(fix): Comments that end in an emoji no longer lose their last word.
     Bad (plumbing, not user-facing):
       Changelog: Refactor X store
       Changelog: CHE-123 add Y
     In a stack, only the PR that lands on `main` carries the line, for the whole stack.
     `Changelog: none` is only for internal-only changes (CI, scripts, docs, tests). A
     feat, fix or perf PR that changes user-facing code fails the check with `none`:
     write the sentence, or use a non-user-facing type (ci, test, chore).
     Upstream-sync PRs use `Changelog: none`.
     Never name a host, machine or deployment target of one workspace in the sentence
     (for example a server or deploy host). A change that only operates this workspace
     (host setup, deploy, runbook) uses `Changelog: none`. -->

Changelog: <one user-facing sentence, or none>

## Type of Change

- [ ] Bug fix (non-breaking change that fixes an issue)
- [ ] New feature (non-breaking change that adds functionality)
- [ ] Refactor / code improvement (no behavior change)
- [ ] Documentation update
- [ ] Tests (adding or improving test coverage)
- [ ] CI / infrastructure

## Changes Made

<!-- List the specific changes. Include file paths for code changes. -->

-

## How to Test

<!-- Steps to verify this change works. For bugs: reproduction steps + proof that the fix works. -->

1.
2.
3.

## Patterns

<!-- Required when the PR changes web, desktop, ui or views code (CHE-5420; check `ui-pattern-ref`). Add one line outside
     this comment, as its own line, with an id from design/patterns.yml:
       pattern: <id>
       new-pattern: <id> — <reason>
       deviation: <id> — <reason>
     Not a UI change: leave the section empty. -->

## Agent-facing

<!-- Required when the PR touches CLI commands (`server/cmd/multica/`), the agent brief or the daemon
     (`server/internal/daemon/`); a CI check fails without it (CHE-5717). Replace the first line with
     `Agent-facing: yes` or `Agent-facing: no`. On yes, fill `Adoption item:` with what agents or skills must
     change. The daily adoption issue lists every merged and deployed `yes` PR with its owner.
     On yes, also state how adoption is measured (CHE-9922 W5). One line each, in this section:
     - `Adoption signal:` one positive-use signal, naming every entry point of the new path (each CLI command, route, UI action, event).
     - `Adoption base:` the activity base and its minimum, for example `issues created by agents in 7 days, at least 20`.
     - `Adoption target:` for example `3 or more issues by 2 or more agents in 7 days`.
     - `Adoption old-path:` optional. An old-path count never gives PASS alone: 0 calls can mean no activity.
     A yes PR without a signal, base or target line gets the result `unknown` in the adoption issue.
     On yes, also state how agents get the new path (CHE-7712). One `Adoption mode:` line with one value:
     - `default`: the product makes the new path the default. Needs `Adoption proof:`.
     - `refuse`: the product refuses the old path. Needs `Adoption proof:`.
     - `none: <reason>`: agents need no change.
     - `instruction: <skill name> — <why the product cannot use default or refuse>`.
     `Adoption proof:` is a path (a test or a file) that is in this PR's changed files.
     This repo is public: name a skill by its name, never a private path.
     The check reads the live PR body: edit the body, then re-run the failed job, or push. -->

Agent-facing: yes | no
Adoption item:
Adoption mode:
Adoption proof:
Adoption signal:
Adoption base:
Adoption target:
Adoption old-path:

## Cost delta

<!-- Required (CHE-4396). One line each; numbers or a measured range, `unknown` only with how it will be measured. -->

- C1 Cost delta: <vs today, per day or per run: tokens (which model), agent runs, Actions runs/minutes, API calls, USD>
- C2 Optimality check: <cheaper or simpler alternative considered, why rejected>
- C3 Watch: <how observed after rollout (daily usage report, CHE-4324); rollback threshold>

## Upstream merge waiver

<!-- Only for a PR whose sole change is `git merge` of a `multica-ai/multica` tag or `main` into
     `cheese-work/multica`, plus its conflict resolution (standing test-first waiver, CHE-5574 D2 = A).
     Any other PR: leave the section empty. Fill all three lines with full 40-character SHAs
     (stacked layers: P is the previous layer head). -->

P: <fork parent, full SHA>
U: <upstream parent, full SHA>
M: <merge result, full SHA>

<!-- The review pack runs these; the reviewer reads the output.
     - Parents: M has exactly the parents P and U.
     - Provenance of U: fetch into a scratch clone, never trust `ls-remote` (it lists ref tips only).
       `git fetch https://github.com/multica-ai/multica.git <tag-or-main>`, then U equals the fetched tag
       commit, or for fetched `main` `git merge-base --is-ancestor U FETCH_HEAD` holds.
     - Baseline: B = `git merge-tree --write-tree --name-only P U` (deterministic).
     - Resolution edits: the reviewer inspects every edit in `git diff B M` and affirms in the verdict
       that each one resolves the merge. An edit that does not, or that the reviewer cannot classify,
       fails the waiver closed. `git diff B M` touching only files that conflicted in B is a
       necessary check, not proof (fork code can sit inside a conflicted file).
     - Fork code beyond conflict resolution loses the waiver: the PR then needs observed red -> green.
     - Preservation: conflict-resolution code is still verified (migration renumber and migration tests;
       the fork's existing tests for each resolved file; and the required Mobile Safari / WebKit
       back-navigation gate `e2e/mobile-safari-back-navigation.iphone.spec.ts` via CI `e2e` -> `frontend`
       before C00 deploy cutover). -->

## Checklist

- [ ] I have included a thinking path that traces from project context to this change
- [ ] I have run tests locally and they pass
- [ ] I have added or updated tests where applicable
- [ ] If this change affects the UI, I have included before/after screenshots
- [ ] Docs updated (page path under `apps/docs/content/docs/`, all locales) / not user-facing (reason): <path or reason>
- [ ] If I added a new runtime / coding tool / UI tab, I synced the change to **landing copy** (`apps/web/features/landing/i18n/`) and **relevant docs** (`apps/docs/content/docs/`)
- [ ] If this PR touches Chinese product copy, I checked it against `apps/docs/content/docs/developers/conventions.zh.mdx` (terminology, mixed-rule for `task` / `issue` / `skill`)
- [ ] I have considered and documented any risks above
- [ ] I will address all reviewer comments before requesting merge

## AI Disclosure

<!-- Most PRs involve AI coding tools — that's totally fine! We're curious about your process. -->

**AI tool used:** <!-- e.g. Claude Code, Cursor, GitHub Copilot, Multica Agent, N/A -->

**Prompt / approach:**
<!-- How did you use AI to produce this code? Share your prompt, conversation link, or describe your approach. This helps the team learn from each other's AI workflows. -->


## Screenshots (optional)

<!-- If applicable, add screenshots showing the change in action. -->
