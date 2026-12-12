import type { ReactNode } from "react";
import { act, cleanup, renderHook, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { WSClient } from "@multica/core/api/ws-client";
import { useRealtimeSync, type RealtimeSyncStores } from "@multica/core/realtime";
import { setCurrentWorkspace } from "@multica/core/platform";
import { renderWithI18n } from "../../test/i18n";

// CHE-12195: a routed process ask writes a comment with no decision id, so the
// open Decisions view learns of it only from decision_delegation:created.
const api = vi.hoisted(() => ({
  listOpenDecisionRequests: vi.fn(),
  listDelegatedDecisions: vi.fn(),
  getOpenDecisionCounts: vi.fn(),
  archiveStaleDecisions: vi.fn(),
}));
vi.mock("@multica/core/api", async (importActual) => ({ ...(await importActual<typeof import("@multica/core/api")>()), api }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/paths", async (importActual) => ({
  ...(await importActual<typeof import("@multica/core/paths")>()),
  useWorkspaceSlug: () => "acme",
  useHasOnboarded: () => true,
  resolvePostAuthDestination: () => "/",
}));
vi.mock("@multica/core/permissions", () => ({ useCurrentMember: () => ({ role: "owner" }) }));
vi.mock("../../navigation", () => ({
  AppLink: ({ children, href, ...rest }: { children: ReactNode; href: string }) => <a href={href} {...rest}>{children}</a>,
}));

import { OpenDecisionsBadge } from "./open-decisions-badge";

describe("the open Decisions badge learns of a new delegation without a reload", () => {
  const handlers: Record<string, (payload: unknown) => void> = {};
  let qc: QueryClient;
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>;

  beforeEach(() => {
    setCurrentWorkspace("acme", "ws-1");
    qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    api.listOpenDecisionRequests.mockReset().mockResolvedValue([]);
    api.listDelegatedDecisions.mockReset().mockResolvedValue([]);
    api.getOpenDecisionCounts.mockReset().mockResolvedValue({ active: 0, paused_parked: 0, total: 0, delegated: 0 });
    const ws = {
      on: (event: string, handler: (payload: unknown) => void) => { handlers[event] = handler; return () => {}; },
      onAny: () => () => {},
      onReconnect: () => () => {},
    } as unknown as WSClient;
    renderHook(() => useRealtimeSync(ws, { authStore: { getState: () => ({ user: { id: "u1" } }) } } as unknown as RealtimeSyncStores), { wrapper });
    renderWithI18n(
      <QueryClientProvider client={qc}>
        <OpenDecisionsBadge />
      </QueryClientProvider>,
    );
  });
  afterEach(cleanup);

  it("goes from no badge to Leader-delegated: 1 on decision_delegation:created", async () => {
    await act(async () => { await Promise.resolve(); });
    expect(screen.queryByRole("button")).toBeNull();
    api.getOpenDecisionCounts.mockResolvedValue({ active: 0, paused_parked: 0, total: 0, delegated: 1 });
    await act(async () => { handlers["decision_delegation:created"]!({ delegation_id: "d-1", issue_id: "issue-1" }); });
    expect(await screen.findByRole("button", { name: "Leader-delegated: 1" })).toBeInTheDocument();
  });
});
