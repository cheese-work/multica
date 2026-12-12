import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { Agent } from "@multica/core/types";
import type { AgentPresenceDetail } from "@multica/core/agents";
import { renderWithI18n } from "../../test/i18n";

const mockIntentNavigate = vi.hoisted(() => vi.fn());

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/paths", () => ({
  useWorkspacePaths: () => ({ agentDetail: (id: string) => `/acme/agents/${id}` }),
}));
const mockDrainTasks = vi.hoisted(() => vi.fn());
const mockToast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("@multica/core/api", () => ({ api: { drainTasks: mockDrainTasks } }));
vi.mock("sonner", () => ({ toast: mockToast }));
vi.mock("../../navigation", () => ({
  AppLink: ({ href, children }: { href: string; children: React.ReactNode }) => (
    <a href={href}>{children}</a>
  ),
  useIntentNavigate: () => mockIntentNavigate,
}));

import { AgentRowActions } from "./agent-row-actions";

const agent = { id: "agent-1", name: "Lambda", archived_at: null } as Agent;

function openMenu(opts: { running?: number; canManage?: boolean } = {}) {
  const running = opts.running ?? 0;
  renderWithI18n(
    <QueryClientProvider client={new QueryClient()}>
      <AgentRowActions
        agent={agent}
        presence={running ? ({ runningCount: running, queuedCount: 0 } as AgentPresenceDetail) : null}
        canManage={opts.canManage ?? false}
        duplicateHref="/acme/agents/new?duplicate=agent-1"
      />
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Row actions" }));
}

beforeEach(() => {
  vi.clearAllMocks();
});

describe("AgentRowActions", () => {
  it("opens the agent's settings in place", () => {
    openMenu();
    fireEvent.click(screen.getByRole("menuitem", { name: "Settings" }));
    expect(mockIntentNavigate).toHaveBeenCalledWith(
      "/acme/agents/agent-1?view=general",
      "push",
    );
  });

  it("stops running runs gracefully without a confirm dialog or a cancel", async () => {
    mockDrainTasks.mockResolvedValue({ steered: 2, task_ids: ["t1", "t2"] });
    openMenu({ running: 2, canManage: true });
    fireEvent.click(screen.getByRole("menuitem", { name: "Stop gracefully" }));
    await waitFor(() => expect(mockDrainTasks).toHaveBeenCalledWith({ agent_id: "agent-1" }));
    await waitFor(() => expect(mockToast.success).toHaveBeenCalledWith("Stop requested: 2 run(s) notified"));
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("reports when no run could be notified", async () => {
    mockDrainTasks.mockResolvedValue({ steered: 0, task_ids: [] });
    openMenu({ running: 1, canManage: true });
    fireEvent.click(screen.getByRole("menuitem", { name: "Stop gracefully" }));
    await waitFor(() => expect(mockToast.success).toHaveBeenCalledWith("No runs to notify"));
  });

  it("shows a failure toast when the request fails", async () => {
    mockDrainTasks.mockRejectedValue(new Error("boom"));
    openMenu({ running: 1, canManage: true });
    fireEvent.click(screen.getByRole("menuitem", { name: "Stop gracefully" }));
    await waitFor(() => expect(mockToast.error).toHaveBeenCalledWith("boom"));
  });

  it("hides graceful stop when nothing is running or the viewer cannot manage the agent", () => {
    openMenu({ running: 0, canManage: true });
    expect(screen.queryByRole("menuitem", { name: "Stop gracefully" })).toBeNull();
  });

  it("hides graceful stop from a viewer who cannot manage the agent", () => {
    openMenu({ running: 1, canManage: false });
    expect(screen.queryByRole("menuitem", { name: "Stop gracefully" })).toBeNull();
  });
});
