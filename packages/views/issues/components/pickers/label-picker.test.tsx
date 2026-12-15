import { act, fireEvent, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import { renderWithI18n } from "../../../test/i18n";
import { LabelPicker } from "./label-picker";
import { hover, setTruncated, tooltipPopup } from "../../../test/truncation-test-utils";

const spies = vi.hoisted(() => ({
  push: vi.fn(),
  listTypes: [] as string[],
  attachIssue: vi.fn(),
  attachSkill: vi.fn(),
  create: vi.fn(),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/paths", () => ({ useWorkspacePaths: () => ({ settings: () => "/settings" }) }));
vi.mock("../../../navigation", () => ({ useNavigation: () => ({ push: spies.push }) }));
vi.mock("@tanstack/react-query", () => ({ useQuery: () => ({ data: [{ id: "bug", name: "Bug", color: "#ff0000" }] }) }));
vi.mock("@multica/core/labels", () => ({
  labelListOptions: (_wsId: string, resourceType: string) => {
    spies.listTypes.push(resourceType);
    return {};
  },
  issueLabelsOptions: () => ({}),
  resourceLabelsOptions: () => ({}),
  useAttachLabel: () => ({ mutate: spies.attachIssue }),
  useDetachLabel: () => ({ mutate: vi.fn() }),
  useAttachResourceLabel: () => ({ mutate: spies.attachSkill }),
  useDetachResourceLabel: () => ({ mutate: vi.fn() }),
  useCreateLabel: () => ({ mutate: spies.create, isPending: false }),
}));
afterEach(() => {
  vi.restoreAllMocks();
  spies.push.mockReset();
  spies.attachIssue.mockReset();
  spies.attachSkill.mockReset();
  spies.create.mockReset();
  spies.listTypes = [];
});

describe("LabelPicker trigger semantics", () => {
  it("uses non-native semantics for the compound trigger and opens from the keyboard without warnings", async () => {
    const error = vi.spyOn(console, "error");
    const user = userEvent.setup();
    renderWithI18n(<LabelPicker selectedIds={["bug"]} onSelectedIdsChange={() => {}} />);
    const trigger = screen.getByRole("button", { name: /^Bug/ }).closest('[data-trigger="popover"]')!;
    expect(trigger.tagName).toBe("DIV");
    expect(trigger).not.toHaveAttribute("type");
    (trigger as HTMLElement).focus();
    await user.keyboard("{Enter}");
    expect(screen.getByRole("dialog")).toBeVisible();
    expect(error).not.toHaveBeenCalled();
  });
  it("keeps chip removal independent from opening the picker", async () => {
    const change = vi.fn();
    renderWithI18n(<LabelPicker selectedIds={["bug"]} onSelectedIdsChange={change} />);
    screen.getByRole("button", { name: "Remove label Bug" }).focus();
    await userEvent.keyboard("{Enter}");
    expect(change).toHaveBeenCalledWith([]);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });
  it("retains native buttons for empty and custom triggers across selection changes", () => {
    const error = vi.spyOn(console, "error");
    const { rerender } = renderWithI18n(<LabelPicker selectedIds={[]} />);
    expect(document.querySelector('[data-trigger="popover"]')?.tagName).toBe("BUTTON");
    rerender(<LabelPicker selectedIds={["bug"]} />);
    expect(document.querySelector('[data-trigger="popover"]')?.tagName).toBe("DIV");
    rerender(<LabelPicker selectedIds={["bug"]} triggerRender={<button type="button" />} />);
    expect(document.querySelector('[data-trigger="popover"]')?.tagName).toBe("BUTTON");
    expect(screen.queryByRole("button", { name: "Remove label Bug" })).not.toBeInTheDocument();
    expect(error).not.toHaveBeenCalled();
  });
});

describe("LabelPicker on a skill", () => {
  it("creates a skill label inline and attaches it to the skill", async () => {
    const user = userEvent.setup();
    spies.create.mockImplementation((_data, opts) => opts.onSuccess({ id: "new", name: "Docs" }));
    renderWithI18n(<LabelPicker skillId="skill-1" open onOpenChange={() => {}} />);

    expect(spies.listTypes).toContain("skill");
    expect(spies.listTypes).not.toContain("issue");
    await user.type(screen.getByPlaceholderText("Find or create a label..."), "Docs{Enter}");

    expect(spies.create).toHaveBeenCalledWith(
      expect.objectContaining({ name: "Docs", resource_type: "skill" }),
      expect.anything(),
    );
    expect(spies.attachSkill).toHaveBeenCalledWith("new");
    expect(spies.attachIssue).not.toHaveBeenCalled();
  });

  it("manages labels on the skill tab of Settings → Labels", async () => {
    const user = userEvent.setup();
    renderWithI18n(<LabelPicker skillId="skill-1" open onOpenChange={() => {}} />);

    await user.click(screen.getByRole("button", { name: "Manage labels..." }));
    expect(spies.push).toHaveBeenCalledWith("/settings?tab=labels&scope=skill");
  });
});

describe("LabelPicker chip truncation tooltip (CHE-12459)", () => {
  const renderPicker = (open: boolean) => {
    const view = renderWithI18n(
      <TooltipProvider delay={0}>
        <LabelPicker selectedIds={["bug"]} open={open} onOpenChange={() => {}} />
      </TooltipProvider>,
    );
    // The chip name is the `.truncate` span inside the chip.
    setTruncated(view.container, true);
    return view;
  };

  it("shows the full label name on hover when the chip clips it", async () => {
    renderPicker(false);
    await hover(document.querySelector<HTMLElement>("[data-slot='label-chip'] .truncate")!);
    expect(tooltipPopup()).toHaveTextContent("Bug");
  });

  it("shows the full label name on keyboard focus", async () => {
    renderPicker(false);
    const name = document.querySelector<HTMLElement>("[data-slot='label-chip'] .truncate")!;
    fireEvent.focus(name);
    await screen.findByText("Bug", { selector: "[data-slot='tooltip-content'], [data-slot='tooltip-content'] *" });
  });

  it("does not stack the chip tooltip on an explicit picker tooltip", async () => {
    const view = renderWithI18n(
      <TooltipProvider delay={0}>
        <LabelPicker selectedIds={["bug"]} tooltip="Edit labels" />
      </TooltipProvider>,
    );
    setTruncated(view.container, true);
    const name = document.querySelector<HTMLElement>("[data-slot='label-chip'] .truncate")!;
    // Keyboard focus opens the chip tooltip when nothing suppresses it (see the
    // focus test above); with an explicit picker tooltip it must stay closed.
    fireEvent.focus(name);
    await act(async () => {
      await new Promise((r) => setTimeout(r, 100));
    });
    // The picker's own tooltip opens; the chip's "Bug" tooltip must not stack.
    const text = Array.from(document.querySelectorAll("[data-slot='tooltip-content']"), (n) => n.textContent).join("|");
    expect(text).toContain("Edit labels");
    expect(text).not.toContain("Bug");
  });

  it("shows nothing while the picker popover is open", async () => {
    renderPicker(true);
    await hover(document.querySelector<HTMLElement>("[data-slot='label-chip'] .truncate")!);
    expect(tooltipPopup()).toBeNull();
  });
});
