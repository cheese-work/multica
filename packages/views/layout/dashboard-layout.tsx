"use client";

import type { ReactNode } from "react";
import { SidebarProvider } from "@multica/ui/components/ui/sidebar";
import { WorkspaceTrialNotices } from "../billing/trial-notices";
import { AppearanceSync } from "../common/appearance-sync";
import { ModalRegistry } from "../modals/registry";
import { SourceBackfillModal } from "../onboarding/source-backfill-modal";
import { AppRail } from "./app-rail";
import { AppBottomBar } from "./bottom-bar";
import { AppShellProvider } from "./app-shell-context";
import { CompactNavSheet } from "./compact-nav-sheet";
import { DashboardGuard } from "./dashboard-guard";
import { NavigationProgress } from "./navigation-progress";
import { ShellRouteDataPrefetch } from "./route-data-prefetch";
import { SpacePanel } from "./space-panel";
import { WorkspacePresencePrefetch } from "./workspace-presence-prefetch";
import { AppShellSkeleton } from "./workspace-loader";
import { GlobalShortcuts } from "./global-shortcuts";
import { MachinePauseBanner } from "./machine-pause-banner";
import { MachineBannerHeaderSlot } from "./machine-banner-toggle";
import { WorkspacePauseBanner } from "./workspace-pause-banner";
import { OpenDecisionsChip } from "./open-decisions-chip";
import { useIsResolvedNonGuest } from "@multica/core/permissions";
import { useCurrentWorkspace } from "@multica/core/paths";

interface DashboardLayoutProps {
  children: ReactNode;
  /** Rendered inside the content column (e.g. ChatWindow, ChatFab — absolute-positioned overlays) */
  extra?: ReactNode;
  /** Loading indicator */
  loadingIndicator?: ReactNode;
}

/**
 * The content card: the space panel and the page share one surface on the
 * app shell, split by a single hairline. From `md` up the bottom bar sits
 * under it, in place of a bottom margin; below `md` the card is the whole
 * window. Desktop builds the same card in its own layout, under the tab bar.
 */
export function AppShellCard({ children }: { children: ReactNode }) {
  return (
    <main data-mc="page" className="relative flex min-h-0 min-w-0 flex-1 flex-row overflow-hidden bg-page-canvas md:mt-2 md:mr-2 md:rounded-page md:shadow-page md:ring-1 md:ring-page-border">
      <SpacePanel />
      <div className="relative flex min-w-0 flex-1 flex-col overflow-hidden">{children}</div>
    </main>
  );
}

/**
 * The shell's banners. A guest (MUL-9420) is refused the fork's affected-machine
 * and open-decision endpoints, so the machine banner, its header toggle and the
 * open-decisions chip stay out of a guest's shell.
 */
function MemberShellBanners({ children }: { children: ReactNode }) {
  const wsId = useCurrentWorkspace()?.id;
  // Mount the member-only banners only once the role is known: while the member
  // list loads `guest` is false, and their queries would start and be refused.
  const memberKnown = useIsResolvedNonGuest(wsId);
  return (
    <>
      {memberKnown && <MachinePauseBanner />}
      <WorkspacePauseBanner />
      {memberKnown && <OpenDecisionsChip />}
      <WorkspaceTrialNotices />
      <MachineBannerHeaderSlot enabled={memberKnown}>{children}</MachineBannerHeaderSlot>
    </>
  );
}

export function DashboardLayout({
  children,
  extra,
  loadingIndicator,
}: DashboardLayoutProps) {
  return (
    <>
      <AppearanceSync />
      <DashboardGuard
        loadingFallback={
          loadingIndicator ? (
            <div className="flex h-dvh items-center justify-center">
              {loadingIndicator}
            </div>
          ) : (
            <AppShellSkeleton />
          )
        }
      >
        {/* Fills the screen with its content inside the safe area, so the
            strips match what borders them: the card below `md`, where it is
            the whole window, the app shell from `md` up. `data-app-shell`
            lifts the body's side insets (apps/web/app/globals.css). */}
        <SidebarProvider
          data-app-shell=""
          className="h-dvh min-h-0 overflow-hidden bg-page-canvas pt-[env(safe-area-inset-top)] pr-[env(safe-area-inset-right)] pb-[env(safe-area-inset-bottom)] has-data-[keyboard-open]:pb-0 pl-[env(safe-area-inset-left)] [--sidebar-wrapper-fill:var(--page-canvas)] md:bg-app-shell md:[--sidebar-wrapper-fill:var(--app-shell)]"
        >
          <AppShellProvider>
            <ShellRouteDataPrefetch>
              <GlobalShortcuts />
              <WorkspacePresencePrefetch />
              <AppRail className="hidden md:flex" />
              <CompactNavSheet />
              <div className="flex min-w-0 flex-1 flex-col">
                <AppShellCard>
                  <NavigationProgress />
                  <MemberShellBanners>{children}</MemberShellBanners>
                  <ModalRegistry />
                  <SourceBackfillModal />
                  {extra}
                </AppShellCard>
                <AppBottomBar />
              </div>
            </ShellRouteDataPrefetch>
          </AppShellProvider>
        </SidebarProvider>
      </DashboardGuard>
    </>
  );
}
