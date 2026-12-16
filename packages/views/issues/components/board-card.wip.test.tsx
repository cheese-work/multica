import { render } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { Issue } from "@multica/core/types";
import { NavigationProvider, type NavigationAdapter } from "../../navigation";
import {
  IssueSurfaceActionsProvider,
  type IssueSurfaceActions,
} from "../surface/actions-context";
import { BoardCardContent } from "./board-card";

const queryData = vi.hoisted(() => new Map<string, unknown[]>());

vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-query")>()),
  useQuery: ({ queryKey }: { queryKey: readonly unknown[] }) => ({
    data: queryData.get(queryKey.join("/")) ?? [],
  }),
}));

vi.mock("@multica/core/hooks", () => ({
  useWorkspaceId: () => "ws-1",
}));

vi.mock("@multica/core/properties", () => ({
  propertyListOptions: () => ({ queryKey: ["properties"] }),
}));

vi.mock("@multica/core/auth", () => ({
  useAuthStore: (selector: (state: { user: { id: string } }) => unknown) =>
    selector({ user: { id: "viewer-1" } }),
}));

vi.mock("@multica/core/agents", () => ({
  isAgentRuntimeBound: () => true,
  useAgentPresenceDetail: () => ({ availability: "offline", workload: null }),
}));

vi.mock("@multica/core/paths", () => ({
  useCurrentWorkspace: () => ({ id: "ws-1", slug: "acme" }),
  useWorkspacePaths: () => ({
    memberDetail: (id: string) => `/acme/members/${id}`,
    agentDetail: (id: string) => `/acme/agents/${id}`,
    squadDetail: (id: string) => `/acme/squads/${id}`,
  }),
}));

const viewState = vi.hoisted(() => ({
  viewMode: "board",
  grouping: "status",
  swimlaneGrouping: "assignee",
  cardProperties: {
    priority: false,
    description: false,
    assignee: true,
    startDate: true,
    dueDate: true,
    project: false,
    childProgress: false,
    labels: false,
  },
  cardPropertyIds: [],
}));

vi.mock("@multica/core/issues/stores/view-store-context", () => ({
  useViewStore: (selector: (state: typeof viewState) => unknown) => selector(viewState),
}));

vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({
    getActorName: (type: string) => `Assigned ${type}`,
    getActorInitials: () => "AA",
    getActorAvatarUrl: () => null,
  }),
}));

vi.mock("../../i18n", () => ({
  useLocale: () => "en",
  useT: () => ({ t: () => "Translated" }),
  useTimeAgo: () => () => "now",
}));

vi.mock("../../agents/components/agent-profile-card", () => ({
  AgentProfileCard: () => null,
}));

vi.mock("../../agents/components/agent-live-peek-card", () => ({
  AgentLivePeekCard: () => null,
}));

vi.mock("../../members/member-profile-card", () => ({
  MemberProfileCard: () => null,
}));

vi.mock("../../squads/components/squad-profile-card", () => ({
  SquadProfileCard: () => null,
}));

vi.mock("./issue-agent-activity-indicator", () => ({
  IssueAgentActivityIndicator: () => null,
}));

const navigation: NavigationAdapter = {
  push: vi.fn(),
  replace: vi.fn(),
  back: vi.fn(),
  pathname: "/acme/issues",
  searchParams: new URLSearchParams(),
  hash: "",
  getShareableUrl: (path) => `https://app.example${path}`,
};

const actions: IssueSurfaceActions = {
  isPending: false,
  createIssue: vi.fn(),
  updateIssue: vi.fn(),
  moveIssue: vi.fn(),
  batchUpdate: vi.fn().mockResolvedValue({ updated: 1 }),
  batchDelete: vi.fn().mockResolvedValue(undefined),
};


function makeIssue(wip?: Issue["wip"]): Issue {
  return {
    id: "issue-1",
    workspace_id: "ws-1",
    number: 1,
    identifier: "MUL-1",
    title: "Card with WIP state",
    description: null,
    status: "todo",
    priority: "none",
    assignee_type: "agent",
    assignee_id: "agent-1",
    creator_type: "member",
    creator_id: "member-1",
    parent_issue_id: null,
    project_id: null,
    position: 1,
    stage: null,
    start_date: null,
    due_date: null,
    metadata: {},
    properties: {},
    labels: [],
    created_at: "2026-08-12T00:00:00Z",
    updated_at: "2026-08-12T00:00:00Z",
    ...(wip ? { wip } : {}),
  };
}

const heldWip: Issue["wip"] = {
  started_at: null,
  owner_id: "agent-1",
  hold: { reason: "owner_wip_full", scope: "owner", since: "2026-12-15T09:00:00Z", limit: 3, in_flight: 3, task_id: "t-1", owner_id: "agent-1" },
  parked: null,
};

function renderCard(issue: Issue) {
  return render(
    <NavigationProvider value={navigation}>
      <IssueSurfaceActionsProvider actions={actions}>
        <BoardCardContent issue={issue} editable />
      </IssueSurfaceActionsProvider>
    </NavigationProvider>,
  );
}

// CHE-12945: the owner's WIP chip sits beside the agent assignee, and the
// held and parked badges sit in the chip row.
describe("BoardCardContent WIP state", () => {
  it("shows the agent assignee's WIP n/L chip", () => {
    queryData.set("workspaces/ws-1/agents", [{ id: "agent-1", wip: { count: 3, limit: 3, enabled: true } }]);
    const { container } = renderCard(makeIssue());
    const chip = container.querySelector('[data-wip="chip"]');
    expect(chip).not.toBeNull();
    expect(chip).toHaveAttribute("data-full", "true");
  });

  it("shows no chip while the cap is off or the agent is unknown", () => {
    queryData.set("workspaces/ws-1/agents", [{ id: "agent-1", wip: { count: 1, limit: 0, enabled: false } }]);
    expect(renderCard(makeIssue()).container.querySelector('[data-wip="chip"]')).toBeNull();
  });

  it("shows the held badge on a held todo card and none on a card without WIP state", () => {
    queryData.set("workspaces/ws-1/agents", []);
    const held = renderCard(makeIssue(heldWip));
    expect(held.container.querySelector('[data-wip="held"]')).not.toBeNull();
    held.unmount();
    expect(renderCard(makeIssue()).container.querySelector('[data-wip="held"]')).toBeNull();
  });

  it("shows the parked badge", () => {
    queryData.set("workspaces/ws-1/agents", []);
    const parked: Issue["wip"] = { started_at: null, owner_id: "agent-1", hold: null, parked: { parked_at: "2026-12-15T02:00:00Z", from: "in_progress", idle_since: null, ttl_hours: null, owner_id: "agent-1", activity_id: "a-1" } };
    expect(renderCard(makeIssue(parked)).container.querySelector('[data-wip="parked"]')).not.toBeNull();
  });
});
