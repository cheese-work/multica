// Real AssigneePicker + PropertyPicker: a cut-off assignee name shows in full
// on hover and keyboard focus, and never stacks on the open popover (CHE-12376).
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { I18nProvider } from "@multica/core/i18n/react";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import enIssues from "../../../locales/en/issues.json";
import { AssigneePicker } from "./assignee-picker";
import { hover, setTruncated, tooltipPopup } from "../../../test/truncation-test-utils";

vi.mock("@tanstack/react-query", () => ({
  useQuery: () => ({ data: [] }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/auth", () => ({ useAuthStore: () => ({ id: "user-1" }) }));
vi.mock("@multica/core/agents", () => ({ isAgentRuntimeBound: () => true }));
vi.mock("@multica/core/permissions", () => ({
  canAssignAgentToIssue: () => ({ allowed: true }),
}));
vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: () => "Ada Lovelace-Babbage The Very Long" }),
}));
vi.mock("@multica/core/workspace/queries", () => ({
  memberListOptions: () => ({ queryKey: ["members"] }),
  agentListOptions: () => ({ queryKey: ["agents"] }),
  squadListOptions: () => ({ queryKey: ["squads"] }),
}));
vi.mock("../../../common/actor-avatar", () => ({
  ActorAvatar: () => <span data-testid="actor-avatar" />,
}));

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
});

function renderPicker(open = false) {
  return render(
    <I18nProvider locale="en" resources={{ en: { issues: enIssues } }}>
      <TooltipProvider delay={0}>
        <AssigneePicker
          assigneeType="member"
          assigneeId="user-1"
          onUpdate={() => {}}
          open={open}
          onOpenChange={() => {}}
        />
      </TooltipProvider>
    </I18nProvider>,
  );
}

describe("AssigneePicker truncation tooltip", () => {
  it("shows the full name on hover when the trigger clips it", async () => {
    const { container } = renderPicker();
    setTruncated(container, true);
    await hover(screen.getByRole("button"));
    expect(tooltipPopup()).toHaveTextContent("Ada Lovelace-Babbage The Very Long");
  });

  it("shows the full name on keyboard focus", async () => {
    const { container } = renderPicker();
    setTruncated(container, true);
    fireEvent.focus(screen.getByRole("button"));
    await screen.findByText("Ada Lovelace-Babbage The Very Long", { selector: "[data-slot='tooltip-content'] *, [data-slot='tooltip-content']" });
  });

  it("stays closed when the name fits", async () => {
    const { container } = renderPicker();
    setTruncated(container, false);
    await hover(screen.getByRole("button"));
    expect(tooltipPopup()).toBeNull();
  });

  it("stays closed while the picker popover is open", async () => {
    const { container } = renderPicker(true);
    setTruncated(container, true);
    await hover(container.querySelector("button")!);
    expect(tooltipPopup()).toBeNull();
  });
});
