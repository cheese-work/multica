import type { ReactNode } from "react";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@multica/core/i18n/react";
import type { IssueProperty, IssuePropertyValue, Label } from "@multica/core/types";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import enIssues from "../../../locales/en/issues.json";
import enProjects from "../../../locales/en/projects.json";
import enLabels from "../../../locales/en/labels.json";
import enCommon from "../../../locales/en/common.json";
import { DateOnlyPicker } from "../../../common/date-only-picker";
import { LabelChip } from "../../../labels/label-chip";
import { ProjectPicker } from "../../../projects/components/project-picker";
import { CustomPropertyValueInput } from "./custom-property-picker";
import { PriorityPicker } from "./priority-picker";
import { StagePicker } from "./stage-picker";
import { StartDatePicker } from "./start-date-picker";
import { DueDatePicker } from "./due-date-picker";

// Issue Detail sidebar rows (CHE-12459): each picker trigger reveals its full
// value on hover only while the text is cut off, and never while its own
// popover is open.

vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-query")>()),
  useQuery: (options: { queryKey?: unknown[] }) => ({
    data:
      options.queryKey?.[0] === "projects"
        ? [{ id: "project-1", title: "A very long project title for the sidebar", icon: null }]
        : [],
  }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/projects/queries", () => ({
  projectListOptions: () => ({ queryKey: ["projects"] }),
}));
vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: (_kind: string, id: string) => `Actor ${id}` }),
}));
vi.mock("../../../common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));
vi.mock("../../../projects/components/project-icon", () => ({
  ProjectIcon: () => <span />,
}));

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
});

const popup = () => document.querySelector("[data-slot='tooltip-content']");

function Wrap({ children }: { children: ReactNode }) {
  return (
    <I18nProvider
      locale="en"
      resources={{ en: { issues: enIssues, projects: enProjects, labels: enLabels, common: enCommon } }}
    >
      <TooltipProvider delay={0}>{children}</TooltipProvider>
    </I18nProvider>
  );
}

/** jsdom never lays anything out: model a clipped (or fitting) text box. */
function setBox(el: Element, truncated: boolean) {
  (el as HTMLElement).style.overflowX = "hidden";
  Object.defineProperties(el, {
    scrollWidth: { configurable: true, value: truncated ? 240 : 80 },
    clientWidth: { configurable: true, value: 100 },
    scrollHeight: { configurable: true, value: 20 },
    clientHeight: { configurable: true, value: 20 },
  });
}

/** Marks the trigger's text clipped (or not), then hovers the trigger. */
async function hoverTrigger(text: string | RegExp, truncated: boolean) {
  // The trigger precedes the portalled popover, so it is the first match.
  const textEl = screen.getAllByText(text)[0]!;
  const trigger = textEl.closest("button") ?? textEl;
  setBox(textEl, truncated);
  vi.useFakeTimers();
  try {
    fireEvent.pointerEnter(trigger, { pointerType: "mouse" });
    await act(async () => {
      vi.advanceTimersByTime(550);
    });
  } finally {
    vi.useRealTimers();
  }
}

describe("PriorityPicker", () => {
  it("shows the full priority when the trigger text is cut off", async () => {
    render(<Wrap><PriorityPicker priority="urgent" onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger("Urgent", true);
    expect(popup()).toHaveTextContent("Urgent");
  });

  it("shows nothing when the text fits", async () => {
    render(<Wrap><PriorityPicker priority="urgent" onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger("Urgent", false);
    expect(popup()).toBeNull();
  });

  it("shows nothing while the popover is open", async () => {
    render(<Wrap><PriorityPicker priority="urgent" onUpdate={vi.fn()} open onOpenChange={vi.fn()} /></Wrap>);
    await hoverTrigger("Urgent", true);
    expect(popup()).toBeNull();
  });
});

describe("StagePicker", () => {
  it("shows the full stage when the trigger text is cut off", async () => {
    render(<Wrap><StagePicker stage={2} onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger("Stage 2", true);
    expect(popup()).toHaveTextContent("Stage 2");
  });

  it("shows nothing when the text fits", async () => {
    render(<Wrap><StagePicker stage={2} onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger("Stage 2", false);
    expect(popup()).toBeNull();
  });

  it("shows nothing while the popover is open", async () => {
    render(<Wrap><StagePicker stage={2} onUpdate={vi.fn()} open onOpenChange={vi.fn()} /></Wrap>);
    await hoverTrigger("Stage 2", true);
    expect(popup()).toBeNull();
  });
});

describe("ProjectPicker", () => {
  const title = "A very long project title for the sidebar";

  it("shows the full project title when the trigger text is cut off", async () => {
    render(<Wrap><ProjectPicker projectId="project-1" onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger(title, true);
    expect(popup()).toHaveTextContent(title);
  });

  it("shows nothing when the title fits", async () => {
    render(<Wrap><ProjectPicker projectId="project-1" onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger(title, false);
    expect(popup()).toBeNull();
  });

  it("shows nothing while the popover is open", async () => {
    render(<Wrap><ProjectPicker projectId="project-1" onUpdate={vi.fn()} open onOpenChange={vi.fn()} /></Wrap>);
    await hoverTrigger(title, true);
    expect(popup()).toBeNull();
  });
});

describe("date pickers", () => {
  it("shows the full start date when the cold trigger is cut off", async () => {
    render(<Wrap><StartDatePicker startDate="2026-11-05" onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger("Nov 5", true);
    expect(popup()).toHaveTextContent("Nov 5");
  });

  it("shows the full due date when the mounted trigger is cut off", async () => {
    render(<Wrap><DueDatePicker dueDate="2026-11-05" onUpdate={vi.fn()} defaultOpen={false} open={false} onOpenChange={vi.fn()} /></Wrap>);
    await hoverTrigger("Nov 5", true);
    expect(popup()).toHaveTextContent("Nov 5");
  });

  it("shows the placeholder in full when no date is set and it is cut off", async () => {
    render(<Wrap><StartDatePicker startDate={null} onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger(/start date/i, true);
    expect(popup()).toHaveTextContent(/start date/i);
  });

  it("shows nothing when the date fits", async () => {
    render(<Wrap><StartDatePicker startDate="2026-11-05" onUpdate={vi.fn()} /></Wrap>);
    await hoverTrigger("Nov 5", false);
    expect(popup()).toBeNull();
  });

  it("shows nothing while the popover is open", async () => {
    render(
      <Wrap>
        <DateOnlyPicker
          value="2026-11-05"
          onChange={vi.fn()}
          icon={<span />}
          placeholder="Start date"
          emptyLabel="No date"
          open
          onOpenChange={vi.fn()}
        />
      </Wrap>,
    );
    await hoverTrigger("Nov 5", true);
    expect(popup()).toBeNull();
  });
});

describe("LabelChip", () => {
  const label: Label = {
    id: "l-1", workspace_id: "ws-1", name: "A very long label name", color: "#ff0000",
    created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T00:00:00Z",
  };

  it("shows the full label name when the chip text is cut off", async () => {
    render(<Wrap><LabelChip label={label} /></Wrap>);
    await hoverTrigger("A very long label name", true);
    expect(popup()).toHaveTextContent("A very long label name");
  });

  it("shows nothing when the name fits", async () => {
    render(<Wrap><LabelChip label={label} /></Wrap>);
    await hoverTrigger("A very long label name", false);
    expect(popup()).toBeNull();
  });
});

describe("CustomPropertyValueInput", () => {
  const base: IssueProperty = {
    id: "p-1", workspace_id: "ws-1", name: "Prop", type: "text", config: {}, position: 1, archived: false,
    created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T00:00:00Z",
  };
  const options = [
    { id: "o-1", name: "First option name", color: "blue" },
    { id: "o-2", name: "Second option name", color: "red" },
  ];

  function renderInput(
    property: Partial<IssueProperty>,
    value: IssuePropertyValue | undefined,
    extra: { open?: boolean } = {},
  ) {
    return render(
      <Wrap>
        <CustomPropertyValueInput
          property={{ ...base, ...property }}
          value={value}
          onChange={vi.fn()}
          open={extra.open ?? false}
          onOpenChange={vi.fn()}
        />
      </Wrap>,
    );
  }

  it.each([
    ["text", { type: "text" }, "A long reference value", "A long reference value"],
    ["number", { type: "number" }, 123456789, "123456789"],
    ["url", { type: "url" }, "https://example.com/a/long/path", "https://example.com/a/long/path"],
    ["select", { type: "select", config: { options } }, "o-1", "First option name"],
    ["multi_select", { type: "multi_select", config: { options } }, ["o-1", "o-2"], "First option name, Second option name"],
    ["multi_text", { type: "multi_text" }, ["alpha", "beta"], "alpha, beta"],
    ["actor", { type: "actor" }, "member:u-1", "Actor u-1"],
    ["multi_actor", { type: "multi_actor" }, ["member:u-1", "member:u-2"], "Actor u-1, Actor u-2"],
    ["date", { type: "date" }, "2026-11-05", "Nov 5"],
  ] as const)("shows the full %s value when the trigger is cut off", async (_name, prop, value, expected) => {
    renderInput(prop as Partial<IssueProperty>, value as IssuePropertyValue);
    const trigger = document.querySelector<HTMLElement>("[data-slot='popover-trigger']")!;
    const inner = trigger.querySelector<HTMLElement>("span") ?? trigger;
    setBox(inner, true);
    vi.useFakeTimers();
    try {
      fireEvent.pointerEnter(trigger, { pointerType: "mouse" });
      await act(async () => {
        vi.advanceTimersByTime(550);
      });
    } finally {
      vi.useRealTimers();
    }
    expect(popup()).toHaveTextContent(expected);
  });

  it("shows nothing when the value fits", async () => {
    renderInput({ type: "text" }, "short");
    await hoverTrigger("short", false);
    expect(popup()).toBeNull();
  });

  it("shows nothing while the editor popover is open", async () => {
    renderInput({ type: "text" }, "A long reference value", { open: true });
    await hoverTrigger("A long reference value", true);
    expect(popup()).toBeNull();
  });

  it("shows nothing for an empty value", async () => {
    renderInput({ type: "text" }, undefined);
    const trigger = document.querySelector<HTMLElement>("[data-slot='popover-trigger']")!;
    setBox(trigger.firstElementChild ?? trigger, true);
    vi.useFakeTimers();
    try {
      fireEvent.pointerEnter(trigger, { pointerType: "mouse" });
      await act(async () => {
        vi.advanceTimersByTime(550);
      });
    } finally {
      vi.useRealTimers();
    }
    expect(popup()).toBeNull();
  });
});
