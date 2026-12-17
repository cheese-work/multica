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
import { baselineFromQuery, type IssueViewBaseline } from "@multica/core/issue-views/baseline";
import { renderWithI18n } from "../../test/i18n";
import { IssueFilterMenu } from "./issues-header";

vi.mock("@multica/core/hooks", () => ({
  useWorkspaceId: () => "ws-1",
}));

function renderFilterMenu(
  initial: Partial<IssueViewState> = {},
  viewBaseline?: IssueViewBaseline,
) {
  setApiInstance({
    listIssueStatuses: async () => ({ statuses: [], categories: [], total: 0 }),
    listProperties: async () => ({ properties: [] }),
  } as unknown as ApiClient);

  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  const store = createStore<IssueViewState>()(viewStoreSlice);
  store.setState(initial);

  renderWithI18n(
    <QueryClientProvider client={qc}>
      <ViewStoreProvider store={store}>
        <IssueFilterMenu
          trigger={<button type="button">Filter</button>}
          viewBaseline={viewBaseline}
        />
      </ViewStoreProvider>
    </QueryClientProvider>,
  );
  return store;
}

async function openBlockedReason() {
  fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  fireEvent.click(await screen.findByRole("menuitem", { name: /^Blocked reason/ }));
  return screen.findByRole("menuitemcheckbox", { name: "Waiting on a dependency" });
}

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
  vi.restoreAllMocks();
});

describe("IssueFilterMenu blocked reason", () => {
  it("selects one reason code and clears it again", async () => {
    const store = renderFilterMenu();
    const dependency = await openBlockedReason();

    fireEvent.click(dependency);
    await waitFor(() => expect(store.getState().blockedReasonFilter).toBe("dependency"));
    expect(dependency).toHaveAttribute("aria-checked", "true");

    fireEvent.click(screen.getByRole("menuitemcheckbox", { name: "Needs another host" }));
    await waitFor(() => expect(store.getState().blockedReasonFilter).toBe("host"));

    fireEvent.click(screen.getByRole("menuitemcheckbox", { name: "Needs another host" }));
    await waitFor(() => expect(store.getState().blockedReasonFilter).toBeNull());
  });

  it("Reset all filters clears the reason", async () => {
    const store = renderFilterMenu({ blockedReasonFilter: "access" });
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    await screen.findByText("Active");
    fireEvent.click(screen.getByRole("menuitem", { name: "Reset all filters" }));
    await waitFor(() => expect(store.getState().blockedReasonFilter).toBeNull());
  });

  it("keeps the choices fixed when the saved view requires a reason", async () => {
    const baseline = baselineFromQuery({ blockedReasonFilter: "dependency" });
    renderFilterMenu({ blockedReasonFilter: "dependency" }, baseline);
    const dependency = await openBlockedReason();
    expect(dependency).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("menuitemcheckbox", { name: "Needs another host" })).toHaveAttribute("aria-disabled", "true");
  });
});
