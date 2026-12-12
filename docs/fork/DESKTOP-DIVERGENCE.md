# apps/desktop divergence ledger

Written for CHE-12620 (parent CHE-12512). Base: fork `main` at `3897bfe80c`, upstream tag `v0.15.0` (`UPSTREAM_VERSION` = `0.15.0`).

Measure it with `git fetch upstream --tags && git diff v0.15.0 --stat -- apps/desktop`. Result when this ledger was written: **45 files, +1222 / -292**.

## Findings

1. **W22 banner logic already lives in `packages/views`.** `MachinePauseBanner`, `MachineBannerHeaderSlot` and their tests are in `packages/views/layout/`, and web mounts them in `DashboardLayout`. The only desktop edit is the mount in `workspace-route-layout.tsx` (+ its test). Upstream's desktop shell has no `DashboardLayout`, so desktop needs one import and two JSX lines to show the banner. Nothing is left to move.
2. **C42 and D22 are not the whole desktop diff.** They explain 3 of the 45 files. The other 42 come from other fork features (see groups below).
3. **An empty `git diff v0.15.0 -- apps/desktop` would delete fork features.** The CLI bootstrap, CLI version stamp, daemon stop and multi-window issue code all have passing tests. Dropping them is a product and risk choice, not a refactor. The CHE-12620 done-when allows "only waived items named in the PR body", so every item is waived below with a reason.

## Waivers

Each group is waived until upstream takes the change or the fork feature is retired. "Pitch" means the ledger rows in `UPSTREAM-READINESS.md` already mark it ready to pitch; no pitch is started here.

| Group | Feature | Files | Reason for waiver |
| --- | --- | --- | --- |
| W22 banner mount | W22 | `src/renderer/src/components/workspace-route-layout.tsx`, `workspace-route-layout.test.tsx` | Upstream desktop has no banner. The logic is shared in `packages/views`; the mount cannot live there because desktop owns its own layout. Pitch with W22. |
| C42 media pages | C42 | `src/renderer/src/pages/media-page.tsx`, `src/renderer/src/routes.tsx` (media route, 2 lines), `src/shared/issue-window.ts` + `issue-window.test.ts`, `src/renderer/src/App.tsx`, `components/issue-window.tsx`, `hooks/use-open-settings-shortcut.ts`, `hooks/use-tab-selection-shortcut.ts`, `platform/issue-window-navigation.tsx`, `platform/navigation.tsx`, `electron.vite.config.ts`, `src/preload/index.ts` + `index.d.ts` | Upstream has no media route. Media windows reuse the issue window host, so the window-kind change spreads across these files. Pitch with C42. |
| D22 / D16 managed CLI download | D22, D16 | `src/main/cli-bootstrap.ts` + test, `src/main/cli-release-asset.ts` (removed here) + test, `src/main/daemon-manager.ts`, `src/main/daemon-manager-cli-bootstrap.test.ts`, `src/renderer/src/components/daemon-settings-tab.tsx` + test, `src/shared/daemon-types.ts`, `src/main/index.ts` | Fork serves the CLI from its own server (CHE-2641) and streams download progress. Upstream downloads from GitHub releases. Keep ours. |
| Daemon profile and stop | fork daemon lifecycle | `src/main/daemon-profile.ts` + test, `src/main/daemon-stop.ts` + test | CHE-1522: stop timeout above the CLI drain wait. Fork-only. |
| CLI version stamp | CHE-1985 | `scripts/bundle-cli.mjs`, `bundle-cli.node-test.mjs`, `bundle-cli.test.mjs`, `scripts/package.mjs`, `package.test.mjs` | The bundled CLI must carry `<UPSTREAM_VERSION>-YYYYMMDD-hhmm` (ICT), not the `git describe` tag. Fork-only release rule. |
| Fork packaging and deps | CHE-4667, CHE-6568, CHE-11951 | `package.json`, `vitest.config.ts`, `test/setup.ts` | High-severity dependency bumps (`react-router-dom`, `electron-builder`, `electron-builder-squirrel-windows`), the `vite` catalog entry, and a longer test timeout for loaded hosts. Re-check each bump when upstream next moves the same line. |
| Shell behaviour | CHE-1837, CHE-9417, CHE-9434 | `src/renderer/src/components/desktop-layout.tsx` + 2 tests, `native-context-menu-overlays.test.tsx`, `platform/tab-coordinator.ts` + test, `routes.wakeups.test.tsx`, `src/main/runtime-config-loader.test.ts` | Websocket lifecycle probe, workspace-gate loading state, tab coordinator and wakeup route tests. Fork fixes layered on upstream files. |

## Next review

- Re-run the measuring command after each upstream sync (`PROCESS.md`, "Sync done") and update this table in the sync PR.
- Pitch candidates in order of size: W22 mount (2 files), C42 (13 files), D22/D16 (11 files).
- Any file in the diff that is not in this table is unwaived divergence: either add a row with a reason or remove the edit.
