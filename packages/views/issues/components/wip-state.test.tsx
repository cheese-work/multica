import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { Agent, IssueWip } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";

const mocks = vi.hoisted(() => ({
  agents: [] as Array<Partial<Agent>>,
  resume: vi.fn(),
  toast: { success: vi.fn(), error: vi.fn() },
}));

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/workspace/queries", () => ({
  workspaceKeys: { agents: (ws: string) => ["workspaces", ws, "agents"] },
  agentListOptions: (ws: string) => ({
    queryKey: ["workspaces", ws, "agents"],
    queryFn: async () => mocks.agents,
  }),
}));
vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: { resumeWipParkedIssue: mocks.resume },
}));
vi.mock("sonner", () => ({ toast: mocks.toast }));
vi.mock("../utils/status-label", () => ({
  useStatusLabel: () => (key: string) => ({ in_progress: "In Progress" })[key] ?? key,
}));

import { ApiError } from "@multica/core/api";
import { AgentWipChip, AgentWipChipById, IssueWipBadges, IssueWipNotice } from "./wip-state";

const NOW = Date.parse("2026-12-15T12:00:00Z");
const held: IssueWip = {
  started_at: null,
  owner_id: "a-1",
  hold: { reason: "owner_wip_full", scope: "owner", since: "2026-12-15T09:00:00Z", limit: 3, in_flight: 3, task_id: "t-1", owner_id: "a-1" },
  parked: null,
};
const parked: IssueWip = {
  started_at: null,
  owner_id: "a-1",
  hold: null,
  parked: { parked_at: "2026-12-15T02:00:00Z", from: "in_progress", idle_since: "2026-12-14T01:00:00Z", ttl_hours: 24, owner_id: "a-1", activity_id: "act-1" },
};

function mount(ui: React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(<QueryClientProvider client={client}>{ui}</QueryClientProvider>);
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.spyOn(Date, "now").mockReturnValue(NOW);
  mocks.agents = [{ id: "a-1", wip: { count: 2, limit: 3, enabled: true } }];
});

describe("AgentWipChip", () => {
  it("shows WIP n/L and marks a full owner", () => {
    mount(<AgentWipChip wip={{ count: 3, limit: 3, enabled: true }} />);
    const chip = screen.getByText("WIP 3/3");
    expect(chip).toHaveAttribute("data-wip", "chip");
    expect(chip).toHaveAttribute("data-full", "true");
    expect(chip).toHaveAttribute("aria-label", "3 of 3 started-issue slots in use");
  });

  it("is not full below the limit", () => {
    mount(<AgentWipChip wip={{ count: 2, limit: 3, enabled: true }} />);
    expect(screen.getByText("WIP 2/3")).not.toHaveAttribute("data-full");
  });

  it("renders nothing while the cap is off or the agent carries no wip", () => {
    const { container, rerender } = mount(<AgentWipChip wip={{ count: 4, limit: 0, enabled: false }} />);
    expect(container).toBeEmptyDOMElement();
    rerender(<AgentWipChip wip={undefined} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("looks the chip up by agent id for board cards", async () => {
    mount(<AgentWipChipById agentId="a-1" />);
    expect(await screen.findByText("WIP 2/3")).toBeInTheDocument();
  });

  it("renders nothing for an agent the list does not know", async () => {
    const { container } = mount(<AgentWipChipById agentId="missing" />);
    await waitFor(() => expect(container).toBeEmptyDOMElement());
  });
});

describe("IssueWipBadges", () => {
  it("shows the held badge with the owner's live count, the limit and how long", async () => {
    mount(<IssueWipBadges issue={{ wip: held }} />);
    const badge = await screen.findByText("Held: owner WIP full (2/3) since 3h ago");
    expect(badge).toHaveAttribute("data-wip", "held");
  });

  it("falls back to the numbers stamped on the hold when the owner is unknown", () => {
    mocks.agents = [];
    mount(<IssueWipBadges issue={{ wip: held }} />);
    expect(screen.getByText("Held: owner WIP full (3/3) since 3h ago")).toBeInTheDocument();
  });

  it("names a project-scoped hold", () => {
    const wip = { ...held, hold: { ...held.hold!, scope: "project", owner_id: null } };
    mount(<IssueWipBadges issue={{ wip }} />);
    expect(screen.getByText("Held: project WIP full (3/3) since 3h ago")).toBeInTheDocument();
  });

  it("shows the parked badge", () => {
    mount(<IssueWipBadges issue={{ wip: parked }} />);
    expect(screen.getByText("Parked by decay")).toHaveAttribute("data-wip", "parked");
  });

  it("renders nothing for an issue with no WIP state or one that was not loaded", () => {
    const { container, rerender } = mount(<IssueWipBadges issue={{ wip: { started_at: "t", owner_id: "a-1", hold: null, parked: null } }} />);
    expect(container).toBeEmptyDOMElement();
    rerender(<IssueWipBadges issue={{}} />);
    expect(container).toBeEmptyDOMElement();
  });
});

describe("IssueWipNotice", () => {
  it("explains a park and resumes it", async () => {
    const user = userEvent.setup();
    mocks.resume.mockResolvedValue({ id: "i-1", status: "in_progress" });
    mount(<IssueWipNotice issue={{ id: "i-1", wip: parked }} canResume />);
    expect(screen.getByText("Parked by decay")).toBeInTheDocument();
    expect(screen.getByText(/Moved back to backlog from In Progress: idle since .* \(limit 24 h\)/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Resume" }));
    await waitFor(() => expect(mocks.resume).toHaveBeenCalledWith("i-1"));
    await waitFor(() => expect(mocks.toast.success).toHaveBeenCalledWith("Issue resumed."));
  });

  it("tells the person when the owner is at the limit", async () => {
    const user = userEvent.setup();
    mocks.resume.mockRejectedValue(new ApiError("wip full", 409, "Conflict", { code: "wip_full" }));
    mount(<IssueWipNotice issue={{ id: "i-1", wip: parked }} canResume />);
    await user.click(screen.getByRole("button", { name: "Resume" }));
    await waitFor(() =>
      expect(mocks.toast.error).toHaveBeenCalledWith("The owner is at the WIP limit. Finish or park a started issue, then resume."),
    );
  });

  it("tells the person when someone already moved the issue", async () => {
    const user = userEvent.setup();
    mocks.resume.mockRejectedValue(new ApiError("not parked", 409, "Conflict", { code: "not_parked" }));
    mount(<IssueWipNotice issue={{ id: "i-1", wip: parked }} canResume />);
    await user.click(screen.getByRole("button", { name: "Resume" }));
    await waitFor(() => expect(mocks.toast.error).toHaveBeenCalledWith("This issue is no longer parked."));
  });

  it("offers no resume to someone who cannot", () => {
    mount(<IssueWipNotice issue={{ id: "i-1", wip: parked }} canResume={false} />);
    expect(screen.getByText("Parked by decay")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
  });

  it("offers no resume for a held issue, which only waits for a slot", () => {
    mount(<IssueWipNotice issue={{ id: "i-1", wip: held }} canResume />);
    expect(screen.getByRole("status")).toHaveAttribute("data-wip", "notice");
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
  });

  it("renders nothing without WIP state", () => {
    const { container } = mount(<IssueWipNotice issue={{ id: "i-1" }} canResume />);
    expect(container).toBeEmptyDOMElement();
  });
});
