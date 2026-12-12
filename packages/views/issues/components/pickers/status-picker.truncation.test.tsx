// @vitest-environment jsdom
// Real StatusPicker + PropertyPicker: a cut-off status label shows in full on
// hover, and never stacks on the open popover (CHE-12376).
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { buildIssueStatusCatalog } from "@multica/core/issue-statuses";
import type { IssueStatusEntry } from "@multica/core/types";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import { renderWithI18n } from "../../../test/i18n";
import { StatusPicker } from "./status-picker";
import { hover, setTruncated, tooltipPopup } from "../../../test/truncation-test-utils";

const QA: IssueStatusEntry = {
  id: "qa",
  workspace_id: "workspace-1",
  key: "qa",
  name: "Quality Assurance And Sign-off Pending",
  description: "",
  category: "started",
  color: "#ec7a2d",
  is_system: false,
  position: 1,
  archived_at: null,
  created_at: "",
  updated_at: "",
};

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/issue-statuses/hooks", () => ({
  useIssueStatuses: () => buildIssueStatusCatalog([QA]),
}));
vi.mock("@multica/core/issue-workflows", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/issue-workflows")>()),
  useProjectWithWorkflow: () => ({
    project: null,
    workflow: null,
    defaultWorkflow: null,
    resolved: true,
    retry: () => {},
  }),
}));
vi.mock("sonner", () => ({ toast: { error: vi.fn() } }));
vi.mock("../../../workflows/handoff-confirm-dialog", () => ({
  WorkflowHandoffConfirmDialog: () => null,
}));
vi.mock("../../../common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));
vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: () => "Unknown" }),
}));

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
});

function renderPicker(open = false) {
  return renderWithI18n(
    <TooltipProvider delay={0}>
      <StatusPicker status="qa" onUpdate={() => {}} open={open} onOpenChange={() => {}} />
    </TooltipProvider>,
  );
}

describe("StatusPicker truncation tooltip", () => {
  it("shows the full status name on hover when the trigger clips it", async () => {
    const { container } = renderPicker();
    setTruncated(container, true);
    await hover(screen.getByRole("button"));
    expect(tooltipPopup()).toHaveTextContent("Quality Assurance And Sign-off Pending");
  });

  it("shows the full status name on keyboard focus", async () => {
    const { container } = renderPicker();
    setTruncated(container, true);
    fireEvent.focus(screen.getByRole("button"));
    await screen.findByText("Quality Assurance And Sign-off Pending", {
      selector: "[data-slot='tooltip-content'], [data-slot='tooltip-content'] *",
    });
  });

  it("stays closed when the label fits", async () => {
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
