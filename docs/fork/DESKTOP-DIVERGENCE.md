# apps/desktop divergence ledger

Written for CHE-12620 (parent CHE-12512). Base: upstream tag `v0.15.1` (`UPSTREAM_VERSION` = `0.15.1`). First written against `v0.15.0`; re-measured after the fork merged `v0.15.1`.

Measure it with `git fetch upstream --tags && git diff v0.15.1 --stat -- apps/desktop`. Result after this change: **31 files** (+1100 / -268). Before it, against `v0.15.0`: 45 files (+1222 / -292).

## Sunset (removed from `apps/desktop`)

The Web-only fork UI rule applies to W22 and C42, so their desktop edits are removed and desktop tracks upstream for them.

| Feature | Removed from desktop | Where it stays |
| --- | --- | --- |
| W22 machine pause banner | The `MachinePauseBanner` and `MachineBannerHeaderSlot` mount in `workspace-route-layout.tsx` and its test | `packages/views/layout/` (banner, header slot, tests); web mounts it in `DashboardLayout` |
| C42 media viewer pages | The media route in `routes.tsx`, `pages/media-page.tsx`, the `openMediaWindow` IPC (`main/index.ts`, `preload/index.ts`, `preload/index.d.ts`, both navigation providers), the media window kind in `shared/issue-window.ts` and its test, `issue-window.tsx`, the two shortcut hooks, and the `@multica/core` bundling in `electron.vite.config.ts` | `packages/views/media/`, `packages/core/paths/media.ts`, and the web route. Without `openMediaWindow`, `packages/views/media/media-context.tsx` falls back to opening a new tab |

User-visible effect on desktop: no machine pause banner, and a media link opens through the fallback instead of a dedicated window. The banner logic was already shared in `packages/views`, so nothing moved.

The `App.tsx` window-kind checks (`kind !== "main"`) also came from C42 and are reverted. The rest of the `App.tsx` diff (WebSocket lifecycle probe) is a separate fork change and stays.

## Waivers (still differs from upstream)

Reasons come from `UPSTREAM-READINESS.md` and `UPSTREAM-OVERLAP.md`. No upstream PR is open for any group, so each stays until one is, or until the fork feature is retired.

| Group | Files | Why it stays | Upstream status |
| --- | --- | --- | --- |
| Managed CLI download (D22 and D16) | `src/main/cli-bootstrap.ts` + test, `src/main/cli-release-asset.ts` (removed here) + test, `src/main/daemon-manager.ts`, `src/main/daemon-manager-cli-bootstrap.test.ts`, `src/shared/daemon-types.ts`, `src/renderer/src/components/daemon-settings-tab.tsx` + test | The fork serves the CLI from its own server (CHE-2641) and shows download progress. Upstream downloads from GitHub releases. D22 is a "fork integration" row in `UPSTREAM-READINESS.md`; D16 is "reconcile with upstream first". | Not ready to pitch |
| Daemon profile and stop | `src/main/daemon-profile.ts` + test, `src/main/daemon-stop.ts` + test | CHE-1522: stop timeout above the CLI drain wait. | Fork-only |
| CLI version stamp | `scripts/bundle-cli.mjs`, `scripts/bundle-cli.node-test.mjs`, `scripts/bundle-cli.test.mjs`, `scripts/package.mjs`, `scripts/package.test.mjs` | The bundled CLI carries `<UPSTREAM_VERSION>-YYYYMMDD-hhmm` (ICT), not the `git describe` tag (CHE-1985). | Fork-only release rule |
| Fork packaging and deps | `package.json`, `vitest.config.ts`, `test/setup.ts`, `src/renderer/src/components/tab-content.tsx` | High-severity dependency bumps (`react-router-dom`, `electron-builder`, `electron-builder-squirrel-windows`; CHE-4667), the `vite` catalog entry, a longer test timeout for loaded hosts, and the `RouterProvider` prop rename (`useTransitions`, was `unstable_useTransitions`) that the `react-router-dom` bump needs. | Re-check each bump when upstream moves the same line |
| Shell behaviour | `src/renderer/src/App.tsx` (WebSocket probe), `components/desktop-layout.tsx` + 2 tests (workspace-gate loading state), `platform/tab-coordinator.ts` + test, `components/native-context-menu-overlays.test.tsx`, `routes.wakeups.test.tsx`, `src/main/runtime-config-loader.test.ts` | Fork fixes layered on upstream files (CHE-1837, CHE-9417, CHE-9434). Test-only files here follow the shell and daemon changes above. | Fork-only |

Mixed files: `src/main/daemon-manager.ts`, `daemon-types.ts` and `daemon-settings-tab.tsx` carry the CLI download change only; `src/main/index.ts` carries nothing now that the media IPC is gone.

## Next review

- Re-run the measuring command after each upstream sync (`PROCESS.md`, "Sync done") and update this ledger in the sync PR.
- Any file in the diff that is not in a table row is unwaived divergence: add a row with a reason or remove the edit.
