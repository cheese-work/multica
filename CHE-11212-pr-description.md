## Problem

Agent merges of an updated base can expose private task branch names in generated commit messages. Editing draft PR metadata also needs fresh guard validation without starting unrelated CI jobs.

## Goal

Keep merge messages neutral and validate current PR metadata while the PR remains a draft.

## Proposal

The managed-checkout brief now requires an explicit neutral merge message and preserves the existing prohibition on rebase and force-push. The existing `pr-guard-rules-edit.yml` reruns only the reusable PR guard check on title and body edits, including while a PR stays draft.

## Related Issue

Closes CHE-11212

## Changelog

Changelog: Merging an updated base into a managed checkout no longer exposes private branch names.

## Type of Change

- [x] Bug fix (non-breaking change that fixes an issue)
- [x] Tests (adding or improving test coverage)
- [x] CI / infrastructure

## Changes Made

- Added the neutral merge-message rule to the managed-checkout brief used by `multica repo checkout`.
- Added a rendered brief regression test that checks the message rule and history-rewrite restriction.
- Kept the existing draft metadata guard workflow, which validates title/body edits with the guard-only check.

## How to Test

1. `cd server && go test ./internal/daemon/execenv -run TestManagedCheckoutBriefUsesPublicSafeMergeMessage -count=1` — passed.
2. `node --test scripts/public-fork-guard.test.mjs scripts/pr-guards-guard-check.test.mjs` — 57 tests passed.
3. `git diff --check` — passed.

## Agent-facing

Agent-facing: yes
Adoption item: Use the neutral explicit message when merging an updated base into a managed checkout.
Adoption mode: default
Adoption proof: server/internal/daemon/execenv/runtime_config_repo_ref_test.go
Adoption signal: Agent task runs that merge an updated base into a managed checkout use the neutral message instruction.
Adoption base: Agent task runs in 7 days, at least 20
Adoption target: 3 or more task runs by 2 or more agents in 7 days

## Cost delta

- CI: no additional run for draft metadata edits; the existing guard-only workflow is retained.
- Runtime: no additional service or dependency.
