// CHE-12534: taking an issue from an agent or squad stops that assignee's
// active runs unless the picker's stop box is cleared. The picker sends an
// explicit `false` for a cleared box and nothing otherwise.
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { I18nProvider } from "@multica/core/i18n/react";
import enIssues from "../../../locales/en/issues.json";
import { useAssigneePicksStore } from "@multica/core/issues/stores/assignee-picks-store";
import { AssigneePicker } from "./assignee-picker";

const MEMBERS = [{ user_id: "user-1", name: "Ada Lovelace", role: "member" }];
const AGENTS = [{ id: "agent-1", name: "Builder", archived_at: null, visibility: "workspace" }];

vi.mock("@tanstack/react-query", () => ({
  useQuery: ({ queryKey }: { queryKey: string[] }) => {
    if (queryKey[0] === "members") return { data: MEMBERS };
    if (queryKey[0] === "agents") return { data: AGENTS };
    return { data: [] };
  },
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/auth", () => ({ useAuthStore: () => ({ id: "user-1" }) }));
vi.mock("@multica/core/agents", () => ({ isAgentRuntimeBound: () => true }));
vi.mock("@multica/core/permissions", () => ({ canAssignAgentToIssue: () => ({ allowed: true }) }));
vi.mock("@multica/core/workspace/hooks", () => ({ useActorName: () => ({ getActorName: () => "Builder" }) }));
vi.mock("@multica/core/workspace/queries", () => ({
  memberListOptions: () => ({ queryKey: ["members"] }),
  agentListOptions: () => ({ queryKey: ["agents"] }),
  squadListOptions: () => ({ queryKey: ["squads"] }),
}));
vi.mock("../../../common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));

type PickerProps = Partial<React.ComponentProps<typeof AssigneePicker>>;

function renderPicker(onUpdate: (updates: unknown) => void, props: PickerProps = {}) {
  return render(
    <I18nProvider locale="en" resources={{ en: { issues: enIssues } }}>
      <AssigneePicker
        assigneeType="agent"
        assigneeId="agent-1"
        onUpdate={onUpdate}
        open
        onOpenChange={() => {}}
        {...props}
      />
    </I18nProvider>,
  );
}

const STOP_LABEL = "Stop the current assignee's active runs";

describe("AssigneePicker stop-runs choice", () => {
  beforeEach(() => {
    useAssigneePicksStore.setState({ byScope: {} });
  });

  it("is checked by default and a pick sends no override", async () => {
    const onUpdate = vi.fn();
    renderPicker(onUpdate);
    const box = await screen.findByRole("checkbox", { name: STOP_LABEL });
    expect(box.getAttribute("aria-checked")).toBe("true");

    await userEvent.click(screen.getByText("Ada Lovelace"));

    expect(onUpdate).toHaveBeenCalledWith({ assignee_type: "member", assignee_id: "user-1" });
  });

  it("sends an explicit false for a reassignment when cleared", async () => {
    const onUpdate = vi.fn();
    renderPicker(onUpdate);
    await userEvent.click(await screen.findByRole("checkbox", { name: STOP_LABEL }));

    await userEvent.click(screen.getByText("Ada Lovelace"));

    expect(onUpdate).toHaveBeenCalledWith({
      assignee_type: "member",
      assignee_id: "user-1",
      stop_previous_assignee_runs: false,
    });
  });

  it("sends an explicit false for an unassignment when cleared", async () => {
    const onUpdate = vi.fn();
    renderPicker(onUpdate);
    await userEvent.click(await screen.findByRole("checkbox", { name: STOP_LABEL }));

    await userEvent.click(screen.getAllByText("Unassigned").at(-1)!);

    expect(onUpdate).toHaveBeenCalledWith({
      assignee_type: null,
      assignee_id: null,
      stop_previous_assignee_runs: false,
    });
  });

  it("is hidden when there is no agent or squad run to stop", async () => {
    for (const props of [
      { assigneeType: null, assigneeId: null },
      { assigneeType: "member" as const, assigneeId: "user-1" },
      { mixed: true, assigneeType: null, assigneeId: null },
    ]) {
      const { unmount } = renderPicker(vi.fn(), props);
      await screen.findByText("Members");
      expect(screen.queryByRole("checkbox")).toBeNull();
      unmount();
    }
  });
});
