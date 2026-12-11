import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import type { GitHubRepoBindingsResponse } from "@multica/core/types";
import enCommon from "../../locales/en/common.json";
import enSettings from "../../locales/en/settings.json";

const mockList = vi.hoisted(() => vi.fn());
const mockSync = vi.hoisted(() => vi.fn());
const toastMock = vi.hoisted(() => ({ success: vi.fn(), warning: vi.fn(), error: vi.fn() }));

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/api", () => ({
  api: { listGitHubRepoBindings: mockList, syncGitHubRepoBindings: mockSync },
}));
vi.mock("sonner", () => ({ toast: toastMock }));

import { GitHubRepoBindingRows } from "./github-repo-binding-rows";

const TEST_RESOURCES = { en: { common: enCommon, settings: enSettings } };

function Wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={client}>
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        {children}
      </I18nProvider>
    </QueryClientProvider>
  );
}

const BASE: GitHubRepoBindingsResponse = {
  repositories: [
    {
      url: "https://github.com/acme/widgets.git",
      full_name: "acme/widgets",
      github_repo_id: 501,
      bound: true,
      synced_at: "2026-12-11T10:00:00Z",
    },
    {
      url: "https://github.com/acme/new.git",
      full_name: "acme/new",
      github_repo_id: null,
      bound: false,
      synced_at: null,
    },
  ],
  bound_count: 1,
  unbound_count: 1,
  can_manage: true,
  sync_configured: true,
};

beforeEach(() => vi.clearAllMocks());

describe("GitHubRepoBindingRows", () => {
  it("shows each repository as bound with its ID or unbound", async () => {
    mockList.mockResolvedValue(BASE);
    render(<GitHubRepoBindingRows canManage />, { wrapper: Wrapper });

    expect(await screen.findByText("1 bound · 1 unbound")).toBeInTheDocument();
    expect(screen.getByText("acme/widgets")).toBeInTheDocument();
    expect(screen.getByText("ID 501")).toBeInTheDocument();
    expect(screen.getByText("acme/new")).toBeInTheDocument();
    expect(screen.getByText("Unbound")).toBeInTheDocument();
    expect(screen.getByText(/cannot check them out/)).toBeInTheDocument();
  });

  it("syncs from the GitHub App and shows the refreshed state", async () => {
    mockList.mockResolvedValue(BASE);
    mockSync.mockResolvedValue({
      ...BASE,
      bound_count: 2,
      unbound_count: 0,
      repositories: BASE.repositories.map((r) => ({ ...r, bound: true, github_repo_id: 777 })),
    });
    render(<GitHubRepoBindingRows canManage />, { wrapper: Wrapper });

    await userEvent.click(await screen.findByRole("button", { name: "Sync repositories" }));

    await waitFor(() => expect(mockSync).toHaveBeenCalledTimes(1));
    expect(await screen.findByText("2 bound · 0 unbound")).toBeInTheDocument();
    expect(toastMock.success).toHaveBeenCalledWith("Repository IDs synced");
  });

  it("reports a failed sync without changing the list", async () => {
    mockList.mockResolvedValue(BASE);
    mockSync.mockRejectedValue(new Error("boom"));
    render(<GitHubRepoBindingRows canManage />, { wrapper: Wrapper });

    await userEvent.click(await screen.findByRole("button", { name: "Sync repositories" }));

    await waitFor(() => expect(toastMock.error).toHaveBeenCalledWith("Failed to sync repositories"));
    expect(screen.getByText("1 bound · 1 unbound")).toBeInTheDocument();
  });

  it("hides the sync button from members and disables it without GitHub App credentials", async () => {
    mockList.mockResolvedValue(BASE);
    const { unmount } = render(<GitHubRepoBindingRows canManage={false} />, { wrapper: Wrapper });
    expect(await screen.findByText("acme/widgets")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Sync repositories" })).not.toBeInTheDocument();
    unmount();

    mockList.mockResolvedValue({ ...BASE, sync_configured: false });
    render(<GitHubRepoBindingRows canManage />, { wrapper: Wrapper });
    expect(await screen.findByRole("button", { name: "Sync repositories" })).toBeDisabled();
  });

  it("renders nothing when the workspace has no GitHub repositories", async () => {
    mockList.mockResolvedValue({ ...BASE, repositories: [], bound_count: 0, unbound_count: 0 });
    const { container } = render(<GitHubRepoBindingRows canManage />, { wrapper: Wrapper });
    await waitFor(() => expect(mockList).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });
});
