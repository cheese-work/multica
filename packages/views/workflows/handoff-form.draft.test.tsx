// @vitest-environment jsdom

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { resetAllRegisteredDrafts } from "@multica/core/drafts";
import { setCurrentWorkspace } from "@multica/core/platform";
import { buildIssueStatusCatalog } from "@multica/core/issue-statuses";
import { agentListOptions, memberListOptions } from "@multica/core/workspace/queries";
import { projectListOptions } from "@multica/core/projects/queries";
import type { IssueWorkflow } from "@multica/core/types";
import { renderWithI18n } from "../test/i18n";
import { WorkflowHandoffForm } from "./handoff-form";

vi.mock("@multica/core/api", () => ({ api: {}, clientErrorMessage: () => null }));
const mutate = vi.hoisted(() => vi.fn());
vi.mock("@multica/core/issue-workflows", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/issue-workflows")>()),
  useSetWorkflowHandoff: () => ({ mutateAsync: mutate, isPending: false }),
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/issue-statuses/hooks", () => ({ useIssueStatuses: () => buildIssueStatusCatalog([]) }));
vi.mock("../common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));

const workflow = {
  id: "wf-1",
  workspace_id: "ws-1",
  name: "Delivery",
  description: "",
  is_default: false,
  steps: ["todo", "in_progress", "done"].map((status_key) => ({
    status_key,
    handler: { type: "none" as const },
    instructions: "",
  })),
  project_ids: [],
  created_at: "",
  updated_at: "",
} as unknown as IssueWorkflow;

function withInstructions(instructions: string, routeByInstructions = false): IssueWorkflow {
  return {
    ...workflow,
    steps: workflow.steps.map((s) => (s.status_key === "in_progress"
      ? { ...s, handler: { type: "agent" as const, id: "agent-1" }, instructions, route_by_instructions: routeByInstructions }
      : s)),
  };
}

const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });

function tree(wf: IssueWorkflow) {
  return (
    <QueryClientProvider client={qc}>
      <WorkflowHandoffForm workflow={wf} statusKey="in_progress" canEdit />
    </QueryClientProvider>
  );
}

function mount(wf: IssueWorkflow = workflow) {
  qc.setQueryData(agentListOptions("ws-1").queryKey, [{ id: "agent-1", name: "Builder", archived_at: null }] as never);
  qc.setQueryData(memberListOptions("ws-1").queryKey, [] as never);
  qc.setQueryData(projectListOptions("ws-1").queryKey, { projects: [] } as never);
  return renderWithI18n(tree(wf));
}

beforeEach(async () => {
  mutate.mockReset();
  localStorage.clear();
  resetAllRegisteredDrafts();
  setCurrentWorkspace("acme", "ws-1");
  await new Promise((r) => queueMicrotask(() => r(null)));
});
afterEach(cleanup);

// The handler is one picker, and the instructions a rich editor: pick through
// the list and type into the editor's textbox, as a person does.
async function pickBuilder() {
  fireEvent.click(screen.getByRole("button", { name: "Choose who to hand to" }));
  fireEvent.click(await screen.findByText("Builder"));
}
async function typeInstructions(text: string) {
  const box = await screen.findByRole("textbox");
  await userEvent.click(box);
  // Replace what is there, as `fireEvent.change` on a textarea did.
  await userEvent.keyboard("{Control>}a{/Control}");
  await userEvent.keyboard(text);
}

describe("WorkflowHandoffForm draft", () => {
  it("keeps the chosen handler and typed instructions across a remount", async () => {
    const first = mount();
    await pickBuilder();
    await typeInstructions("Write the test first");
    first.unmount();

    mount();
    expect(screen.getByRole("button", { name: "Choose who to hand to" }).textContent).toContain("Builder");
    expect(screen.getByRole("textbox").textContent).toBe("Write the test first");
  });

  it("keeps unsaved edits when the saved step refreshes underneath them", async () => {
    const view = mount();
    await pickBuilder();
    await typeInstructions("My unsent plan");

    view.rerender(tree(withInstructions("Someone else's text")));

    expect(screen.getByRole("textbox").textContent).toBe("My unsent plan");
    expect(screen.getByText(/changed by someone else/)).toBeTruthy();
    view.unmount();
    mount(withInstructions("Someone else's text"));
    expect(screen.getByRole("textbox").textContent).toBe("My unsent plan");
  });

  it("follows the saved step when there are no unsaved edits", () => {
    const view = mount();
    view.rerender(tree(withInstructions("From elsewhere")));
    expect(screen.queryByText(/changed by someone else/)).toBeNull();
  });

  it("holds Save on a conflict, across a remount, until the admin keeps their edits", async () => {
    const view = mount();
    await pickBuilder();
    await typeInstructions("My unsent plan");
    const theirs = withInstructions("Someone else's text");
    view.rerender(tree(theirs));
    const save = () => screen.getByRole("button", { name: "Save" }).hasAttribute("disabled");
    expect(save()).toBe(true);
    view.unmount();

    const again = mount(theirs);
    expect(screen.getByText(/changed by someone else/)).toBeTruthy();
    expect(save()).toBe(true);
    again.unmount();

    mount(theirs);
    fireEvent.click(screen.getByRole("button", { name: "Keep my edits" }));
    expect(screen.queryByText(/changed by someone else/)).toBeNull();
    expect(save()).toBe(false);
  });

  it("keeps text typed while a save is pending, and restores it after a remount", async () => {
    let resolveSave: (w: IssueWorkflow) => void = () => {};
    mutate.mockReturnValue(new Promise<IssueWorkflow>((r) => (resolveSave = r)));
    const view = mount();
    await pickBuilder();
    await typeInstructions("Text A");
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await typeInstructions("Text B");

    // A step newly handed to an agent routes by its instructions, and the server echoes that.
    const savedA = withInstructions("Text A", true);
    await act(async () => resolveSave(savedA));
    view.rerender(tree(savedA));

    expect(screen.getByRole("textbox").textContent).toBe("Text B");
    expect(screen.queryByText(/changed by someone else/)).toBeNull();
    view.unmount();

    mount(savedA);
    expect(screen.getByRole("textbox").textContent).toBe("Text B");
    expect(screen.queryByText(/changed by someone else/)).toBeNull();
  });
});
