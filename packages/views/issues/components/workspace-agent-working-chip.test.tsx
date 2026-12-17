// @vitest-environment jsdom

import { cleanup, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type {
  AgentTask,
  WorkingAgentBreakdownEntry,
  WorkingAgentSummary,
} from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";

const mockState = vi.hoisted(() => ({
  avatarAgentIds: undefined as readonly string[] | undefined,
  buttonVariant: undefined as string | undefined,
  snapshot: [] as AgentTask[],
}));

vi.mock("@multica/core/hooks", () => ({
  useWorkspaceId: () => "ws-1",
}));

vi.mock("@tanstack/react-query", async () => {
  const actual =
    await vi.importActual<typeof import("@tanstack/react-query")>(
      "@tanstack/react-query",
    );
  return {
    ...actual,
    useQuery: () => ({ data: mockState.snapshot }),
  };
});

vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({
    getActorName: (type: string, id: string) =>
      type === "squad" ? `Squad ${id}` : `Agent ${id}`,
    getActorInitials: () => "AG",
    getActorAvatarUrl: () => null,
    hasActor: () => true,
  }),
}));

vi.mock("../../agents/components/agent-avatar-stack", () => ({
  AgentAvatarStack: ({ agentIds }: { agentIds: readonly string[] }) => {
    mockState.avatarAgentIds = agentIds;
    return <div data-testid="agent-avatar-stack">{agentIds.length}</div>;
  },
}));

// The real hover card renders its body only while open. Render it inline so the
// chip's own wiring to the hover body is observable: the MUL-5525 follow-up bug
// was in that wiring (`agents ?? []`), not in the body's rendering.
vi.mock("@multica/ui/components/ui/hover-card", () => ({
  HoverCard: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
  HoverCardTrigger: ({ render }: { render: React.ReactElement }) => render,
  HoverCardContent: ({ children }: { children: React.ReactNode }) => (
    <div data-testid="hover-content">{children}</div>
  ),
}));

vi.mock("@multica/ui/components/ui/button", async () => {
  const actual =
    await vi.importActual<typeof import("@multica/ui/components/ui/button")>(
      "@multica/ui/components/ui/button",
    );
  return {
    ...actual,
    Button: (props: React.ComponentProps<typeof actual.Button>) => {
      mockState.buttonVariant = props.variant ?? undefined;
      return <actual.Button {...props} />;
    },
  };
});

import {
  WorkingAgentsHoverContent,
  WorkspaceAgentWorkingChip,
  chipActivity,
  chipAppearance,
} from "./workspace-agent-working-chip";

function makeAgent(id: string, runningTaskCount = 1): WorkingAgentSummary {
  return { id, running_task_count: runningTaskCount };
}

const UNKNOWN_HOVER = "Agents working: not loaded yet";
const EMPTY_HOVER = "No agents working right now";

beforeEach(() => {
  cleanup();
  vi.clearAllMocks();
  mockState.avatarAgentIds = undefined;
  mockState.buttonVariant = undefined;
});

describe("WorkspaceAgentWorkingChip", () => {
  it("counts exactly the agents the surface projection supplies", () => {
    renderWithI18n(
      <WorkspaceAgentWorkingChip
        value={false}
        onToggle={() => {}}
        agents={[makeAgent("agent-1"), makeAgent("agent-2", 3), makeAgent("agent-3")]}
      />,
    );

    expect(
      screen.getByRole("button", { name: "3 agents working" }),
    ).toBeTruthy();
    expect(mockState.avatarAgentIds).toEqual([
      "agent-1",
      "agent-2",
      "agent-3",
    ]);
    expect(mockState.buttonVariant).toBe("brandSubtle");
  });

  // The whole point of MUL-5525: the chip must not invent a count of its own.
  // A surface whose filters leave no working rows has to read zero even while
  // other agents are busy elsewhere in the workspace.
  it("shows a known zero for a surface with no working rows", () => {
    renderWithI18n(
      <WorkspaceAgentWorkingChip value={false} onToggle={() => {}} agents={[]} />,
    );

    expect(
      screen.getByRole("button", { name: "0 agents working" }),
    ).toBeTruthy();
    expect(screen.queryByTestId("agent-avatar-stack")).toBeNull();
    expect(mockState.buttonVariant).toBe("outline");
    expect(screen.getByText(EMPTY_HOVER)).toBeTruthy();
  });

  it("renders an indeterminate label while the projection is unresolved", () => {
    renderWithI18n(
      <WorkspaceAgentWorkingChip
        value={false}
        onToggle={() => {}}
        agents={undefined}
      />,
    );

    expect(
      screen.getByRole("button", { name: "Agents working: —" }),
    ).toBeTruthy();
    expect(screen.queryByTestId("agent-avatar-stack")).toBeNull();
  });

  // Regression: the chip passed `agents ?? []` to the hover body, so an
  // unresolved projection rendered "No agents working right now" — an assertion
  // of zero on no evidence, from the one surface with room to say otherwise.
  it("does not let the hover body downgrade an unresolved projection to zero", () => {
    renderWithI18n(
      <WorkspaceAgentWorkingChip
        value={false}
        onToggle={() => {}}
        agents={undefined}
      />,
    );

    expect(screen.getByTestId("hover-content").textContent).toBe(UNKNOWN_HOVER);
    expect(screen.queryByText(EMPTY_HOVER)).toBeNull();
  });

  // The neutral tier's muted text is what reads as "idle", so it must not be
  // worn while the answer is still unknown.
  it("does not dim the chip while the projection is unresolved", () => {
    renderWithI18n(
      <WorkspaceAgentWorkingChip
        value={false}
        onToggle={() => {}}
        agents={undefined}
      />,
    );

    const button = screen.getByRole("button", { name: "Agents working: —" });
    expect(mockState.buttonVariant).toBe("outline");
    expect(button.className).not.toContain("text-muted-foreground");
  });

  it("keeps the active filter visually selected after the final agent stops", () => {
    renderWithI18n(
      <WorkspaceAgentWorkingChip value onToggle={() => {}} agents={[]} />,
    );

    expect(mockState.buttonVariant).toBe("brand");
  });
});

describe("WorkingAgentsHoverContent", () => {
  it("says the answer is not loaded yet when the projection is unresolved", () => {
    renderWithI18n(<WorkingAgentsHoverContent agents={undefined} />);

    expect(screen.getByText(UNKNOWN_HOVER)).toBeTruthy();
    expect(screen.queryByText(EMPTY_HOVER)).toBeNull();
  });

  it("says nobody is working only for a resolved empty projection", () => {
    renderWithI18n(<WorkingAgentsHoverContent agents={[]} />);

    expect(screen.getByText(EMPTY_HOVER)).toBeTruthy();
    expect(screen.queryByText(UNKNOWN_HOVER)).toBeNull();
  });

  it("lists the roster with each agent's active run count", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent
        agents={[makeAgent("a1"), makeAgent("a2", 3)]}
      />,
    );

    expect(screen.getByText("2 active agents")).toBeTruthy();
    expect(screen.getByText("Agent a1")).toBeTruthy();
    expect(screen.getByText("1 run")).toBeTruthy();
    expect(screen.getByText("Agent a2")).toBeTruthy();
    expect(screen.getByText("3 runs")).toBeTruthy();
    expect(screen.queryByText(UNKNOWN_HOVER)).toBeNull();
    expect(screen.queryByText(EMPTY_HOVER)).toBeNull();
  });

  it("shows the total active run count beside the agent count", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent
        agents={[makeAgent("a1"), makeAgent("a2", 3)]}
      />,
    );

    const header = screen.getByText("2 active agents").parentElement;
    expect(header?.textContent).toBe("2 active agents4 runs");
  });
});

describe("chipActivity", () => {
  it("keeps unresolved, resolved-empty and non-empty strictly apart", () => {
    expect(chipActivity(undefined)).toBe("unknown");
    expect(chipActivity([])).toBe("none");
    expect(chipActivity([makeAgent("a1")])).toBe("some");
  });
});

describe("chipAppearance", () => {
  it("wears the filled brand tier while the filter is on", () => {
    expect(chipAppearance(true, "some").variant).toBe("brand");
  });

  it("wears the tint tier for activity without the filter", () => {
    expect(chipAppearance(false, "some").variant).toBe("brandSubtle");
  });

  it("wears the plain tier with muted text when nothing is running", () => {
    const appearance = chipAppearance(false, "none");
    expect(appearance.variant).toBe("outline");
    expect(appearance.className).toContain("text-muted-foreground");
  });

  it("stays neutral but undimmed while the projection is unknown", () => {
    const appearance = chipAppearance(false, "unknown");
    expect(appearance.variant).toBe("outline");
    expect(appearance.className).not.toContain("text-muted-foreground");
  });

  it("does not mute the active zero state", () => {
    const appearance = chipAppearance(true, "none");
    expect(appearance.variant).toBe("brand");
    expect(appearance.className).not.toContain("text-muted-foreground");
  });
});

describe("WorkingAgentsHoverContent breakdown", () => {
  const entry = (over: Partial<WorkingAgentBreakdownEntry> = {}): WorkingAgentBreakdownEntry => ({
    host_name: "host-a",
    runtime_name: "rt-a",
    model: "model-x",
    preset_name: "default",
    count: 1,
    ...over,
  });

  it("renders one sub-line without a ×N when the agent has a single tuple", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent
        agents={[{ id: "agent-1", running_task_count: 2, breakdown: [entry({ count: 2 })] }]}
      />,
    );

    const line = screen.getByText("host-a · model-x · default");
    expect(line.getAttribute("title")).toBe(
      "Host: host-a · Runtime: rt-a · Model: model-x · Preset: default",
    );
    expect(screen.getAllByText("2 runs").length).toBeGreaterThan(0);
    expect(screen.queryByText(/×/)).toBeNull();
  });

  it("renders a line with ×count per tuple when runs are split", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent
        agents={[
          {
            id: "agent-1",
            running_task_count: 3,
            breakdown: [
              entry({ count: 2 }),
              entry({ host_name: "host-b", model: "model-y", preset_name: "quick", count: 1 }),
            ],
          },
        ]}
      />,
    );

    expect(screen.getByText("host-a · model-x · default")).toBeTruthy();
    expect(screen.getByText("host-b · model-y · quick")).toBeTruthy();
    expect(screen.getByText("×2")).toBeTruthy();
    expect(screen.getByText("×1")).toBeTruthy();
  });

  it("falls back to the runtime name when the host is unknown", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent
        agents={[
          {
            id: "agent-1",
            running_task_count: 1,
            breakdown: [entry({ host_name: "  ", runtime_name: " rt-a ", model: "  " })],
          },
        ]}
      />,
    );

    expect(screen.getByText("rt-a · — · default")).toBeTruthy();
  });

  it("shows a dash for fields the server could not resolve", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent
        agents={[
          {
            id: "agent-1",
            running_task_count: 1,
            breakdown: [entry({ host_name: "", runtime_name: " ", model: "  " })],
          },
        ]}
      />,
    );

    expect(screen.getByText("— · — · default")).toBeTruthy();
  });

  it("renders only the primary row when the server sent no breakdown", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent agents={[makeAgent("agent-1", 2)]} />,
    );

    expect(screen.getByText("Agent agent-1")).toBeTruthy();
    expect(screen.queryByTestId("working-agent-breakdown")).toBeNull();
  });

  it("renders only the primary row for an empty breakdown", () => {
    renderWithI18n(
      <WorkingAgentsHoverContent
        agents={[{ id: "agent-1", running_task_count: 1, breakdown: [] }]}
      />,
    );

    expect(screen.queryByTestId("working-agent-breakdown")).toBeNull();
  });
});
