import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import type { DecisionConfigChange } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { ConfigChangeViewer } from "./config-change-viewer";

const change: DecisionConfigChange = {
  field: "workflow.instructions",
  target_id: "wf-1",
  keys: [],
  diff_kind: "text",
  diff: [{ old_start: 1, new_start: 1, lines: [" keep", "-old line", "+new line", "+added line"] }],
  after: "keep\nnew line\nadded line",
  before_sha256: "b".repeat(64),
  after_sha256: "c".repeat(64),
  meta: { workflow_name: "Production flow", status_key: "in_review" },
  sha256: "a".repeat(64),
};

const open = (value = change) => renderWithI18n(<ConfigChangeViewer change={value} />);
// The raw value sits behind one collapsed Technical details toggle; Show full is inside it.
const showFull = async (user: ReturnType<typeof userEvent.setup>) => {
  await user.click(screen.getByRole("button", { name: "Technical details" }));
  await user.click(screen.getByRole("button", { name: "Show full" }));
};

describe("ConfigChangeViewer", () => {
  it("names the field, the target and the size of the change", () => {
    open();
    const viewer = screen.getByTestId("config-change-viewer");
    expect(viewer).toHaveTextContent("Workflow step instructions");
    expect(viewer).toHaveTextContent("Workflow: Production flow");
    expect(viewer).toHaveTextContent("+2 −1");
    // The raw target id is technical: it shows only after Technical details opens.
    expect(viewer).not.toHaveTextContent("wf-1");
  });

  it("names the target from the server's target_name and keeps its id and digest behind Technical details", async () => {
    const user = userEvent.setup();
    open({ ...change, field: "workspace.delegated_writes", meta: { target_name: "Acme" } });
    expect(screen.getByTestId("config-change-target")).toHaveTextContent("Target: Acme");
    const viewer = screen.getByTestId("config-change-viewer");
    expect(viewer).not.toHaveTextContent("wf-1");
    expect(viewer).not.toHaveTextContent("a".repeat(64));
    const toggle = screen.getByRole("button", { name: "Technical details" });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    await user.click(toggle);
    expect(viewer).toHaveTextContent("wf-1");
    expect(viewer).toHaveTextContent("a".repeat(64));
  });

  it("draws no row for a line that is blank on both sides", () => {
    open({ ...change, diff: [{ old_start: 1, new_start: 1, lines: ["+", "+   ", "-", "+real line"] }], after: "real line" });
    const rows = within(screen.getByRole("list", { name: "Changes to Workflow step instructions" })).getAllByRole("listitem");
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("real line");
  });

  it("shows only the changed rows on open: old value struck through, new value in a chip, no context line", () => {
    open();
    const rows = screen.getByRole("list", { name: "Changes to Workflow step instructions" });
    expect(rows).toHaveTextContent("old line");
    expect(rows).toHaveTextContent("new line");
    expect(rows).toHaveTextContent("added line");
    expect(rows).not.toHaveTextContent("keep");
    expect(rows.querySelector("del")).toHaveTextContent("old line");
    expect(rows.querySelectorAll("ins")).toHaveLength(2);
    expect(rows.textContent).not.toMatch(/[+−]/);
  });

  it("names each change in words, so status is never colour alone", () => {
    open();
    const rows = within(screen.getByRole("list", { name: "Changes to Workflow step instructions" })).getAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("Changed");
    expect(rows[1]).toHaveTextContent("Added");
  });

  it("shows a removed line with no replacement as Removed", () => {
    open({ ...change, diff: [{ old_start: 1, new_start: 1, lines: ["-gone"] }], after: "" });
    const row = within(screen.getByRole("list", { name: "Changes to Workflow step instructions" })).getByRole("listitem");
    expect(row).toHaveTextContent("Removed");
    expect(row.querySelector("del")).toHaveTextContent("gone");
    expect(row.querySelector("ins")).toBeNull();
  });

  it("does not show the result until Show full is pressed", async () => {
    const user = userEvent.setup();
    open();
    await user.click(screen.getByRole("button", { name: "Technical details" }));
    expect(screen.getByRole("button", { name: "Show full" })).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByRole("region", { name: "Result after approval" })).toBeNull();
  });

  it("opens the full value as written, with no − or + marks, and closes it again", async () => {
    const user = userEvent.setup();
    open();
    await showFull(user);
    const region = screen.getByRole("region", { name: "Result after approval" });
    expect(region).toHaveAttribute("tabindex", "0");
    expect(region.textContent).toBe("keep\nnew line\nadded line");
    expect(screen.getByRole("button", { name: "Hide full" })).toHaveAttribute("aria-expanded", "true");
    await user.click(screen.getByRole("button", { name: "Hide full" }));
    expect(screen.queryByRole("region", { name: "Result after approval" })).toBeNull();
  });

  it.each([
    ["lines", ["a", "b"], "a\nb"],
    ["json", { a: 1 }, '{\n  "a": 1\n}'],
  ] as const)("renders a %s result in Show full", async (diff_kind, after, text) => {
    const user = userEvent.setup();
    open({ ...change, diff_kind, after });
    await showFull(user);
    expect(screen.getByRole("region", { name: "Result after approval" }).textContent).toBe(text);
  });

  it("renders values as text, never as markup", async () => {
    const user = userEvent.setup();
    const evil = '<img src=x onerror="alert(1)"> **bold**';
    const { container } = open({ ...change, diff: [{ old_start: 1, new_start: 1, lines: ["-a", `+${evil}`] }], after: evil });
    await showFull(user);
    expect(container.querySelector("img")).toBeNull();
    expect(screen.getByRole("region", { name: "Result after approval" }).textContent).toBe(evil);
  });

  it("says so when no line changes, and when only whitespace changes", () => {
    const view = open({ ...change, diff: [] });
    expect(screen.getByText("No line changes.")).toBeInTheDocument();
    view.unmount();
    open({ ...change, diff: [], meta: { whitespace_only: true } });
    expect(screen.getByText("Only whitespace or line endings change.")).toBeInTheDocument();
  });

  it("shows a hidden-lines row between distant hunks", () => {
    open({ ...change, diff: [{ old_start: 1, new_start: 1, lines: ["-a", "+b"] }, { old_start: 20, new_start: 20, lines: ["-c", "+d"] }] });
    expect(screen.getByText(/lines? hidden/)).toBeInTheDocument();
  });

  it("shows exactly the added and removed skills of a list diff, one row each", () => {
    const skills = [
      "Review (11111111-1111-1111-1111-111111111111) [enabled]",
      "Deploy (22222222-2222-2222-2222-222222222222) [enabled]",
      "Triage (33333333-3333-3333-3333-333333333333) [enabled]",
    ];
    open({
      ...change,
      field: "agent.skills",
      diff_kind: "lines",
      diff: [{ old_start: 2, new_start: 2, lines: [` ${skills[0]}`, `-${skills[1]}`, `+${skills[2]}`] }],
      after: [skills[0], skills[2]],
      meta: undefined,
    });
    expect(screen.getByTestId("config-change-viewer")).toHaveTextContent("+1 −1");
    const rows = screen.getByRole("list", { name: "Changes to Agent skills" });
    expect(rows.querySelector("del")).toHaveTextContent(skills[1]!);
    expect(rows.querySelector("ins")).toHaveTextContent(skills[2]!);
    expect(rows).not.toHaveTextContent(skills[0]!);
  });

  it("on a long config shows only the changed rows on open, not the whole value", () => {
    const lines = Array.from({ length: 500 }, (_, i) => `setting_${i}: ${i}`);
    open({
      ...change,
      diff: [{ old_start: 250, new_start: 250, lines: [" setting_249: 249", "-setting_250: 250", "+setting_250: 999", " setting_251: 251"] }],
      after: lines.join("\n"),
    });
    const viewer = screen.getByTestId("config-change-viewer");
    expect(viewer.textContent).toContain("setting_250: 999");
    expect(viewer.textContent).not.toContain("setting_100");
    expect(viewer.textContent).not.toContain("setting_249");
    expect(viewer.textContent!.length).toBeLessThan(600);
  });

  it("keeps a long unbroken line wrapping inside a scrolling list and Show full", async () => {
    const user = userEvent.setup();
    const long = "x".repeat(10_000);
    open({ ...change, diff: [{ old_start: 1, new_start: 1, lines: [`-${long}`, `+${long}y`] }], after: `${long}y` });
    expect(screen.getByRole("list", { name: "Changes to Workflow step instructions" })).toHaveClass("overflow-auto", "break-words");
    await showFull(user);
    expect(screen.getByRole("region", { name: "Result after approval" })).toHaveClass("overflow-auto", "break-words");
  });

  it("names the server-resolved workflow and status key of a workflow step change", () => {
    open();
    expect(screen.getByTestId("config-change-workflow")).toHaveTextContent("Workflow: Production flow");
    expect(screen.getByTestId("config-change-status")).toHaveTextContent("Step: in_review");
  });

  it("names no workflow for another field", () => {
    open({ ...change, field: "agent.instructions", meta: undefined });
    expect(screen.queryByTestId("config-change-workflow")).toBeNull();
    expect(screen.queryByTestId("config-change-status")).toBeNull();
  });

  it("lists the settings keys of a settings change", () => {
    open({ ...change, field: "workspace.settings", keys: ["compact_prompt", "auto_compact"] });
    expect(screen.getByTestId("config-change-viewer")).toHaveTextContent("Workspace settings");
    expect(screen.getByTestId("config-change-keys")).toHaveTextContent("compact_prompt, auto_compact");
  });

  it.each([
    ["workspace.routing_agent", "Routing agent"],
    ["workspace.delegated_writes", "Delegated governed writes"],
    ["agent.skills", "Agent skills"],
  ])("names the field %s", (field, label) => {
    open({ ...change, field, meta: undefined });
    expect(screen.getByTestId("config-change-viewer")).toHaveTextContent(label);
  });

  it("shows the server's character counts against the cap, in the server's unit", () => {
    open({ ...change, field: "workspace.context", meta: { unit: "code_points", chars_before: 9990, chars_after: 10000, cap: 10000 } });
    expect(screen.getByTestId("config-change-counts")).toHaveTextContent("Characters: 9,990 → 10,000 of 10,000 allowed");
  });

  it("shows counts without a cap when the server sends none", () => {
    open({ ...change, field: "agent.instructions", meta: { unit: "code_points", chars_before: 120, chars_after: 95 } });
    expect(screen.getByTestId("config-change-counts")).toHaveTextContent("Characters: 120 → 95");
  });

  it.each([
    ["no meta", undefined],
    ["no counts", { unit: "code_points" }],
    ["non-numeric counts", { unit: "code_points", chars_before: "9", chars_after: "10" }],
    ["negative counts", { unit: "code_points", chars_before: -1, chars_after: 3 }],
    ["an unknown unit", { unit: "bytes", chars_before: 1, chars_after: 2 }],
  ])("shows no counts for %s", (_label, meta) => {
    open({ ...change, meta });
    expect(screen.queryByTestId("config-change-counts")).toBeNull();
  });

  it("ignores a non-numeric cap", () => {
    open({ ...change, meta: { unit: "code_points", chars_before: 1, chars_after: 2, cap: "ten" } });
    expect(screen.getByTestId("config-change-counts")).toHaveTextContent("Characters: 1 → 2");
    expect(screen.getByTestId("config-change-counts")).not.toHaveTextContent("allowed");
  });

  describe("Show full with a section scope (CHE-5703)", () => {
    const openFull = async (value: DecisionConfigChange) => {
      const user = userEvent.setup();
      open(value);
      await showFull(user);
      return screen.getByRole("region", { name: "Result after approval" });
    };
    const text = ["intro", "# Alpha", "a1", "# Review exception", "until 14 Nov", "keep", "# Omega", "o1"];

    it("opens only the changed text section of a long config, heading included, with no − or + marks", async () => {
      const long = [...text.slice(0, 3), ...Array.from({ length: 300 }, (_, i) => `filler ${i}`), ...text.slice(3)];
      const start = long.indexOf("# Review exception") + 1;
      const region = await openFull({
        ...change,
        field: "workspace.context",
        after: long.join("\n"),
        meta: { section: { kind: "heading", items: [{ name: "Review exception", start_line: start, end_line: start + 2 }] } },
      });
      expect(region.textContent).toBe("# Review exception\nuntil 14 Nov\nkeep");
      expect(region.textContent).not.toMatch(/^[+−-]/m);
    });

    it("opens only the changed workflow step of a steps change", async () => {
      const steps = [
        { status_key: "todo", handler: { type: "agent", id: "a" } },
        { status_key: "agent_review", handler: { type: "agent", id: "b" } },
        { status_key: "done", handler: { type: "agent", id: "c" } },
      ];
      const region = await openFull({
        ...change,
        field: "workflow.steps",
        diff_kind: "json",
        after: steps,
        meta: { section: { kind: "step", items: [{ name: "agent_review" }] } },
      });
      expect(JSON.parse(region.textContent!)).toEqual([steps[1]]);
    });

    it("opens only the changed settings keys", async () => {
      const region = await openFull({
        ...change,
        field: "workspace.settings",
        keys: ["auto_compact"],
        diff_kind: "json",
        after: { auto_compact: true, other: 1 },
        meta: { section: { kind: "key", items: [{ name: "auto_compact" }] } },
      });
      expect(JSON.parse(region.textContent!)).toEqual({ auto_compact: true });
    });

    it.each([
      ["no scope", undefined],
      ["a line range past the end of the text", { kind: "heading", items: [{ name: "x", start_line: 1, end_line: 99 }] }],
      ["a step the value lacks", { kind: "step", items: [{ name: "nope" }] }],
      ["an unknown kind", { kind: "paragraph", items: [{ name: "x" }] }],
    ])("opens the whole value for %s", async (_label, section) => {
      const region = await openFull({ ...change, after: text.join("\n"), meta: section ? { section } : undefined });
      expect(region.textContent).toBe(text.join("\n"));
    });
  });

  describe("batch write", () => {
    const item = (index: number, field: string, targetName: string, lines: string[], keys: string[] = []) => ({
      index,
      type: "x",
      field,
      target_id: `00000000-0000-4000-8000-00000000000${index}`,
      target_name: targetName,
      before_sha256: "b".repeat(64),
      after_sha256: "c".repeat(64),
      diff_kind: "text",
      keys,
      diff: [{ old_start: 1, new_start: 1, lines }],
    });
    const batch: DecisionConfigChange = {
      ...change,
      field: "config.batch_write",
      target_id: "ws-1",
      after: "=== agent.instructions Planner ===\nnew rule",
      meta: {
        target_count: 3,
        items: [
          item(0, "agent.instructions", "Planner", ["-old rule", "+new rule"]),
          item(1, "squad.instructions", "Core squad", ["+squad line"]),
          item(2, "workspace.settings", "Acme", ['-"auto"', '+"author"'], ["mermaid_orientation"]),
        ],
      },
    };

    it("lists every target by its resolved name with its own counts, collapsed", () => {
      open(batch);
      expect(screen.getByTestId("config-change-viewer")).toHaveTextContent("Batch write");
      expect(screen.getByTestId("config-change-batch-count")).toHaveTextContent("Changes: 3");
      const rows = within(screen.getByRole("list", { name: "Changes in this batch" })).getAllByTestId("config-change-batch-item");
      expect(rows).toHaveLength(3);
      expect(rows[0]).toHaveTextContent("Planner");
      expect(rows[0]).toHaveTextContent("Agent instructions +1 −1");
      expect(rows[1]).toHaveTextContent("Core squad");
      expect(rows[1]).toHaveTextContent("+1 −0");
      expect(rows[2]).toHaveTextContent("Workspace settings");
      expect(screen.queryByText("old rule")).toBeNull();
      expect(screen.getAllByRole("button", { name: /^Show / })[0]).toHaveAttribute("aria-expanded", "false");
    });

    it("opens one target's changed rows without opening the others", async () => {
      const user = userEvent.setup();
      open(batch);
      await user.click(screen.getByRole("button", { name: "Show Planner" }));
      const rows = screen.getByRole("list", { name: "Changes to Planner" });
      expect(rows.querySelector("del")).toHaveTextContent("old rule");
      expect(rows.querySelector("ins")).toHaveTextContent("new rule");
      expect(screen.queryByText("squad line")).toBeNull();
      expect(screen.getByRole("button", { name: "Hide Planner" })).toHaveAttribute("aria-expanded", "true");
      await user.click(screen.getByRole("button", { name: "Hide Planner" }));
      expect(screen.queryByRole("list", { name: "Changes to Planner" })).toBeNull();
    });

    it("shows a settings item's keys when it opens", async () => {
      const user = userEvent.setup();
      open(batch);
      await user.click(screen.getByRole("button", { name: "Show Acme" }));
      expect(screen.getByText("mermaid_orientation")).toBeInTheDocument();
    });

    it("keeps the raw aggregate behind Show full", async () => {
      const user = userEvent.setup();
      open(batch);
      expect(screen.queryByRole("region", { name: "Result after approval" })).toBeNull();
      await showFull(user);
      expect(screen.getByRole("region", { name: "Result after approval" })).toHaveTextContent("=== agent.instructions Planner ===");
    });

    it("falls back to the whole diff when the item list is malformed", () => {
      open({ ...batch, meta: { items: [{ index: 0 }] } });
      expect(screen.queryByTestId("config-change-batch-items")).toBeNull();
      expect(screen.getByRole("list", { name: "Changes to Batch write" })).toBeInTheDocument();
    });
  });
});
