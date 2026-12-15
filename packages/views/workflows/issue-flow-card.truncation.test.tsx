import { act, cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import { renderWithI18n } from "../test/i18n";
import { IssueFlowCard } from "./issue-flow-card";

vi.mock("@multica/core/api", () => ({ api: {}, clientErrorMessage: () => null }));
vi.mock("@multica/core/config", () => ({ useFeatureEnabled: () => true }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/paths", () => ({ useWorkspacePaths: () => ({}) }));
vi.mock("@multica/core/issue-statuses/hooks", () => ({ useIssueStatuses: () => ({}) }));
vi.mock("@multica/core/issue-workflows", () => ({
  useProjectWithWorkflow: () => ({
    project: { id: "p1", title: "P" },
    workflow: { id: "w1", name: "A very long workflow name", steps: [] },
  }),
  useSetIssueWorkflow: () => ({ mutate: vi.fn() }),
}));
vi.mock("../navigation", () => ({ useNavigation: () => ({}) }));
vi.mock("../issues/utils/status-label", () => ({ useStatusLabel: () => (s: string) => s }));
vi.mock("./permissions", () => ({
  useWorkflowPermissions: () => ({ canCreateWorkflow: false, canManageProject: true }),
}));
vi.mock("./step-handler", () => ({
  stepHandlerActor: () => null,
  useStepHandlerLabel: () => () => null,
}));

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
});

async function hover(el: HTMLElement) {
  vi.useFakeTimers();
  try {
    fireEvent.pointerEnter(el, { pointerType: "mouse" });
    await act(async () => {
      vi.advanceTimersByTime(550);
    });
  } finally {
    vi.useRealTimers();
  }
}

function setBox(el: Element, scrollWidth: number, clientWidth: number) {
  Object.defineProperties(el, {
    scrollWidth: { configurable: true, value: scrollWidth },
    clientWidth: { configurable: true, value: clientWidth },
    scrollHeight: { configurable: true, value: 20 },
    clientHeight: { configurable: true, value: 20 },
  });
}

const renderCard = () =>
  renderWithI18n(
    <TooltipProvider delay={0}>
      <IssueFlowCard issueId="i1" projectId="p1" workflowId={null} currentStatus="todo" />
    </TooltipProvider>,
  );
const popup = () => document.querySelector("[data-slot='tooltip-content']");

describe("IssueFlowCard truncation", () => {
  it("keeps the workflow name visible and shows name + source on hover when clipped", async () => {
    renderCard();
    const button = screen.getByRole("button");
    const name = screen.getByText("A very long workflow name");
    expect(name.className).toContain("min-w-[3ch]");
    expect(button.className).toContain("overflow-hidden");
    name.style.overflowX = "hidden"; // jsdom loads no Tailwind
    setBox(name, 240, 60);
    await hover(button);
    expect(popup()).toHaveTextContent(/A very long workflow name\s+\S+/);
  });

  it("shows no tooltip when everything fits", async () => {
    renderCard();
    setBox(screen.getByText("A very long workflow name"), 60, 60);
    await hover(screen.getByRole("button"));
    expect(popup()).toBeNull();
  });
});
