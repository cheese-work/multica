Stacked on #2645 (CHE-12400: same-issue `pr edit/ready/comment/close`). Merge #2645 (or its twin #2646) first; this PR's diff is the second commit only.

## What
A follow-up run on the same issue could not push review-fix commits to the PR branch an earlier run opened: the broker accepted only the run's own pinned branch. `multica git push` now also accepts an **existing** task branch of the same issue (`agent/*/<issue>-<key>`, any agent or run), fast-forward only. PR edit/ready/comment/close across runs of the issue comes from CHE-12400 and is not duplicated here.

## Still refused (`403 wrong_ref`)
- a branch of another issue (including a look-alike prefix such as `task2-1` vs `task-1`)
- non-`agent/` branches, nested keys, the default branch
- a same-issue branch that is not on the remote yet (continue, never create)
- non-fast-forward without a lease; protected-path checks and receipts apply unchanged

Error surface: the refusal now reads `ref "..." is not this run's task branch "...", nor another task branch of the same issue`, shown verbatim by `multica git push` and the shim. No setting or UI control is added, so there is no Web GUI surface to mirror (CHE-11980).

## Tests
`cd server && go test ./internal/daemon/broker -run 'TestPushSibling|TestPushSameIssue|TestPR[A-Z]|TestPushRefusals'` -> `ok` (22 tests PASS), covering: (a) run #2 pushes review fixes to run #1's branch (`TestPushSameIssueSiblingBranch`) and same-issue draft close (`TestPRCloseSameIssueDraftPR`, `TestPRSameIssueAcrossRuns`); (b) other-issue branch refused 403; (c) `main` and non-`agent/` branch refused 403.
Full package: the same 16 tests fail with and without this change on the X99 sandbox (HTTP fake answers 405 to the default-branch lookup); no new failure.

Changelog: none
Agent-facing: yes
Adoption item: a follow-up run may push to an earlier task branch of the same issue instead of opening a new branch
Adoption mode: none: broker accepts the extra branch; no agent action is required
Adoption signal: push refusals `wrong_ref` on same-issue branches drop to zero
Adoption base: 0
Adoption target: 0

Refs: CHE-12591

🤖 Generated with [Claude Code](https://claude.com/claude-code)
