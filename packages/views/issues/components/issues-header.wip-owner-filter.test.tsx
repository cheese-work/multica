// @vitest-environment jsdom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createStore } from "zustand/vanilla";
import { setApiInstance } from "@multica/core/api";
import type { ApiClient } from "@multica/core/api/client";
import {
  type IssueViewState,
  viewStoreSlice,
} from "@multica/core/issues/stores/view-store";
import { ViewStoreProvider } from "@multica/core/issues/stores/view-store-context";
import { baselineFromQuery } from "@multica/core/issue-views/baseline";
import { renderWithI18n } from "../../test/i18n";
import { IssueFilterMenu } from "./issues-header";
import { FilterChipsBar } from "./filter-chips-bar";

vi.mock("@multica/core/hooks", () => ({
  useWorkspaceId: () => "ws-1",
}));

const agents = [
  { id: "agent-1", name: "Alpha Agent", archived_at: null, wip: { count: 2, limit: 3, enabled: true } },
  { id: "agent-2", name: "Beta Agent", archived_at: null },
  { id: "agent-3", name: "Retired", archived_at: "2026-01-01T00:00:00Z" },
];

function render(ui: (store: ReturnType<typeof makeStore>) => React.ReactNode, initial: Partial<IssueViewState> = {}) {
  setApiInstance({
    listIssueStatuses: async () => ({ statuses: [], categories: [], total: 0 }),
    listProperties: async () => ({ properties: [] }),
    listAgents: async () => agents,
    listMembers: async () => [],
    listSquads: async () => [],
    listProjects: async () => ({ projects: [], total: 0 }),
    listLabels: async () => ({ labels: [], total: 0 }),
  } as unknown as ApiClient);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const store = makeStore();
  store.setState(initial);
  renderWithI18n(
    <QueryClientProvider client={qc}>
      <ViewStoreProvider store={store}>{ui(store)}</ViewStoreProvider>
    </QueryClientProvider>,
  );
  return store;
}

const makeStore = () => createStore<IssueViewState>()(viewStoreSlice);

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
  vi.restoreAllMocks();
});

describe("WIP owner filter (CHE-12945)", () => {
  it("picks one live agent and clears it again", async () => {
    const store = render(() => <IssueFilterMenu trigger={<button type="button">Filter</button>} />);
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: /^WIP owner/ }));
    expect(screen.queryByRole("menuitemcheckbox", { name: "Retired" })).toBeNull();
    // The owner's slots in use sit next to the name when the cap is on.
    const alpha = await screen.findByRole("menuitemcheckbox", { name: /Alpha Agent/ });
    expect(alpha).toHaveTextContent("2/3");
    fireEvent.click(alpha);
    await waitFor(() => expect(store.getState().wipOwnerFilter).toBe("agent-1"));
    fireEvent.click(screen.getByRole("menuitemcheckbox", { name: "Beta Agent" }));
    await waitFor(() => expect(store.getState().wipOwnerFilter).toBe("agent-2"));
    fireEvent.click(screen.getByRole("menuitemcheckbox", { name: "Any owner" }));
    await waitFor(() => expect(store.getState().wipOwnerFilter).toBeNull());
  });

  it("shows a chip named after the owner that removes the filter", async () => {
    const store = render(() => <FilterChipsBar />, { wipOwnerFilter: "agent-1" });
    expect(await screen.findByText("Alpha Agent")).toBeInTheDocument();
    expect(screen.getByText("WIP owner")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Remove.*WIP owner|WIP owner/ }));
    await waitFor(() => expect(store.getState().wipOwnerFilter).toBeNull());
  });

  it("is cleared with every other filter", () => {
    const store = makeStore();
    store.getState().setWipOwnerFilter("agent-1");
    expect(store.getState().wipOwnerFilter).toBe("agent-1");
    store.getState().clearFilters();
    expect(store.getState().wipOwnerFilter).toBeNull();
  });

  // The owner is the only filter on: the menu must still offer a Reset, and
  // Reset must drop it, in a saved view too (a view never pins an owner).
  it("counts as an active filter on its own and Reset clears it", async () => {
    const store = render(() => <IssueFilterMenu trigger={<button type="button">Filter</button>} />, { wipOwnerFilter: "agent-1" });
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    await screen.findByText("Active");
    fireEvent.click(screen.getByRole("menuitem", { name: "Reset all filters" }));
    await waitFor(() => expect(store.getState().wipOwnerFilter).toBeNull());
  });

  it("is dropped by Reset inside a saved view while the view's own filters stay", async () => {
    const baseline = baselineFromQuery({ agentIdleFilter: true });
    const store = render(
      () => <IssueFilterMenu trigger={<button type="button">Filter</button>} viewBaseline={baseline} />,
      { wipOwnerFilter: "agent-1", agentIdleFilter: true },
    );
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Reset all filters" }));
    await waitFor(() => expect(store.getState().wipOwnerFilter).toBeNull());
    expect(store.getState().agentIdleFilter).toBe(true);
  });

  it("clears every chip, the owner included, from the chip bar inside a saved view", async () => {
    const baseline = baselineFromQuery({});
    const store = render(() => <FilterChipsBar viewBaseline={baseline} />, { wipOwnerFilter: "agent-1" });
    expect(await screen.findByText("Alpha Agent")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /^Clear/ }));
    await waitFor(() => expect(store.getState().wipOwnerFilter).toBeNull());
  });
});
