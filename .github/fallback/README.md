# No-queue mode on `main` (CHE-4498 / CHE-11344)

**Active mode.** `cheese-work/multica` retired its merge-queue workflows and `merge_group` triggers in favor of non-strict required PR checks plus full-scope CI on every `push` to `main`.

## Active configuration

- **`ci.yml` main-push CI**: `push: branches: [main]` runs full-scope CI (`backend`, `frontend`, `sqlc` and all gated suites) directly on every push to `main`, even for docs-only commits and with no `CI_PUSH_FULL` or `merge_group` lookup.
- **Per-SHA uncancelled push concurrency**: `ci.yml` uses `github.event_name == 'push' && github.sha` as the push concurrency key and `cancel-in-progress: ${{ github.event_name != 'workflow_dispatch' && github.event_name != 'push' }}`, while preserving shared non-cancelling `ci-dispatch` for `workflow_dispatch` and cancelling superseded `pull_request` runs. Back-to-back pushes to `main` never drop intermediate commit checks required by deploy admission (`deploy/cd/admission.mjs`).
- **Ruleset `22854843`**: does not use a `merge_queue` rule; active required checks are `backend-tests`, `frontend`, `backend`, and `guard-check / PR guard rules` (`.github/ci-policy.yml` records `merge_queue: false`).
- **Bounded main-push retry (CHE-4270 / CHE-11407)**: `backend-test-shards` and `backend-agent-tests` enable bounded one-time Go test retry (`MULTICA_TEST_RERUN_FAILS=1`, `gotestsum@v1.13.0`) and flake reporting (`flakes-backend-tests-*`, `flakes-backend-agent-tests`) on `github.event_name == 'push' && github.ref == 'refs/heads/main'` only; PR, scheduled, and manual runs keep plain `go test`.
- **Standalone PR-guard & cache-warm retirement**: `pr-guard-rules-queue.yml`, `merge-queue-dequeue-report.yml`, `merge-queue-stale-cancel.yml`, `copy-check.yml`, `queue-watch.yml`, and the unapplied fallback patch/ruleset payload were removed. `main-build.yml` runs `daemon-artifact` and `cache-maintenance`. Core queue parsing in `server/internal/guard/reporules_git.go` and `scripts/pr-guard-rules.sh` remains intact for repositories that still use a merge queue.

## Risks and reactivation

- **B3 locale skew (`locales/parity.test.ts`, fast check `locale-parity`)**: two green PRs that touch locales separately can collide when merged in sequence onto `main` and fail the main push CI. Mitigation: keep `locale-parity` running on every PR and fix forward on `main` if push CI turns red.
- **Full merge-queue reactivation**: enabling a merge queue again is not a single-file toggle — it requires restoring `merge_group` workflow triggers and cache reuse paths together with an authorized ruleset update adding the `merge_queue` rule on `22854843`.

## Verification

`node --test scripts/merge-queue-fallback.test.mjs scripts/ci-required-jobs.test.mjs scripts/ci-scope.test.mjs` verifies that `ci.yml` triggers full-scope uncancelled push runs by SHA, omits `merge_group` and `CI_PUSH_FULL`, keeps PR/dispatch concurrency rules intact, and retires the obsolete fallback patch and ruleset JSON.
