import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import type { Workspace } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { ProcessRoutingSection, readProcessRouting } from "./process-routing-section";

vi.mock("@multica/core/api", () => ({ api: { listAgents: vi.fn(), updateWorkspace: vi.fn() } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const LEADER = "11111111-1111-4111-8111-111111111111";
const agent = (id: string, name: string, archived_at: string | null = null) => ({ id, name, archived_at }) as never;
const workspace = (settings: Record<string, unknown>) => ({ id: "ws", settings }) as unknown as Workspace;

function mount(settings: Record<string, unknown>, canEdit = true) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <ProcessRoutingSection workspace={workspace(settings)} canEdit={canEdit} />
    </QueryClientProvider>,
  );
}

describe("readProcessRouting", () => {
  it("reads a saved value and treats anything else as off", () => {
    expect(readProcessRouting({ decision_process_routing: { mode: "route", leader_agent_id: LEADER } })).toEqual({ mode: "route", leaderAgentId: LEADER });
    expect(readProcessRouting({ decision_process_routing: { mode: "block" } })).toEqual({ mode: "off", leaderAgentId: "" });
    expect(readProcessRouting({ decision_process_routing: "route" })).toEqual({ mode: "off", leaderAgentId: "" });
    expect(readProcessRouting(undefined)).toEqual({ mode: "off", leaderAgentId: "" });
  });
});

describe("ProcessRoutingSection", () => {
  beforeEach(() => {
    vi.mocked(api.listAgents).mockReset().mockResolvedValue([agent(LEADER, "Leader"), agent("a2", "Gone", "2026-01-01T00:00:00Z")]);
    vi.mocked(api.updateWorkspace).mockReset().mockResolvedValue({ id: "ws", settings: {} } as never);
  });

  it("will not save warn or route without a leader", async () => {
    const user = userEvent.setup();
    mount({});
    await user.click(screen.getByRole("combobox", { name: "Reversible asks" }));
    await user.click(await screen.findByRole("option", { name: "Route to the leader" }));
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
    expect(screen.getByRole("note")).toHaveTextContent("Choose a leader agent");
  });

  it("saves mode route with the leader and keeps the other settings", async () => {
    const user = userEvent.setup();
    mount({ other_key: 1 });
    await user.click(screen.getByRole("combobox", { name: "Reversible asks" }));
    await user.click(await screen.findByRole("option", { name: "Route to the leader" }));
    await user.click(screen.getByRole("combobox", { name: "Leader agent" }));
    expect(await screen.findByRole("option", { name: "Leader" })).toBeInTheDocument();
    expect(screen.queryByRole("option", { name: "Gone" })).toBeNull(); // archived agents are not offered
    await user.click(screen.getByRole("option", { name: "Leader" }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(api.updateWorkspace).toHaveBeenCalledWith("ws", {
        settings: { other_key: 1, decision_process_routing: { mode: "route", leader_agent_id: LEADER } },
      }),
    );
  });

  it("shows a member the saved value read-only", () => {
    mount({ decision_process_routing: { mode: "route", leader_agent_id: LEADER } }, false);
    expect(screen.getByRole("combobox", { name: "Reversible asks" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(screen.getByRole("note")).toHaveTextContent("Only workspace owners and admins");
  });
});
