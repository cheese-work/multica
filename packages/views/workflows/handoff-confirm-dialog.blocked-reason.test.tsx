// @vitest-environment jsdom

import { cleanup, fireEvent, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import { buildIssueStatusCatalog } from "@multica/core/issue-statuses";
import type { BlockedReasonSelection, WorkflowHandoffPreview } from "@multica/core/types";
import { renderWithI18n } from "../test/i18n";
import { WorkflowHandoffConfirmDialog } from "./handoff-confirm-dialog";

const previewWorkflowHandoff = vi.fn<
  (issueId: string, status: string, projectId?: string, reason?: BlockedReasonSelection) => Promise<WorkflowHandoffPreview>
>();

vi.mock("@multica/core/api", async () => {
  class ApiError extends Error {
    constructor(message: string, readonly status: number) {
      super(message);
    }
  }
  return {
    ApiError,
    api: {
      previewWorkflowHandoff: (...args: Parameters<typeof previewWorkflowHandoff>) => previewWorkflowHandoff(...args),
    },
  };
});
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/issue-statuses/hooks", () => ({
  useIssueStatuses: () =>
    buildIssueStatusCatalog([
      { id: "d", workspace_id: "ws-1", key: "need_decision", name: "Need Decision", description: "", category: "started", color: "#a855f7", is_system: false, position: 2, archived_at: null, created_at: "", updated_at: "" },
    ]),
}));
vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: (_type: string, id: string) => ({ owner: "Owner", decider: "Decider" })[id] ?? "?" }),
}));
vi.mock("../common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));

// What the server answers for a human code: the step it routes to, and its handler.
const routed: WorkflowHandoffPreview = {
  handoff: true,
  workflow_name: "Delivery",
  from_status: "in_progress",
  to_status: "need_decision",
  handler_type: "agent",
  handler_id: "decider",
  previous_assignee_type: "agent",
  previous_assignee_id: "owner",
  previous_runs: [],
  brief: "",
  run_suppressed: true,
};

function renderDialog(blockedReason?: BlockedReasonSelection, onConfirm = vi.fn()) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  renderWithI18n(
    <QueryClientProvider client={qc}>
      <WorkflowHandoffConfirmDialog
        issue={{ id: "issue-1", identifier: "TES-1" }}
        toStatus="blocked"
        blockedReason={blockedReason}
        onCancel={vi.fn()}
        onConfirm={onConfirm}
      />
    </QueryClientProvider>,
  );
  return { onConfirm };
}

afterEach(() => {
  cleanup();
  previewWorkflowHandoff.mockReset();
});

describe("WorkflowHandoffConfirmDialog for a coded move to blocked (CHE-13188)", () => {
  it("previews with the same reason the write carries and binds the routed handler", async () => {
    previewWorkflowHandoff.mockResolvedValue(routed);
    const { onConfirm } = renderDialog({ reason_code: "human" });

    // The destination is the routed step, not the status asked for.
    expect(await screen.findByText("Need Decision")).toBeTruthy();
    expect(previewWorkflowHandoff).toHaveBeenCalledWith("issue-1", "blocked", undefined, { reason_code: "human" });

    fireEvent.click(await screen.findByRole("button", { name: /Move to/ }));
    expect(onConfirm).toHaveBeenCalledWith({
      stopPreviousRuns: false,
      preview: {
        previous_assignee_type: "agent",
        previous_assignee_id: "owner",
        handler_type: "agent",
        handler_id: "decider",
      },
    });
  });

  it("names the routed status and says no run starts for a human route", async () => {
    previewWorkflowHandoff.mockResolvedValue(routed);
    renderDialog({ reason_code: "human" });

    // Title and action name Need Decision, not the Blocked that was asked for.
    expect(await screen.findByText("Move TES-1 to “Need Decision”?")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Move to Need Decision" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Move to Blocked/ })).toBeNull();
    // The assignee changes, and the copy does not promise a run.
    expect(screen.getByText(/No run starts\./).textContent).toBe("The assignee changes from Owner to Decider. No run starts.");
    expect(screen.queryByText(/starts working right away/)).toBeNull();
  });

  it("promises the run when the routed handler does start one", async () => {
    previewWorkflowHandoff.mockResolvedValue({ ...routed, run_suppressed: false });
    renderDialog({ reason_code: "review_gate" });

    await screen.findByText(/starts working right away/);
    expect(screen.queryByText(/No run starts/)).toBeNull();
  });

  it("sends the ref of a dependency with its code", async () => {
    previewWorkflowHandoff.mockResolvedValue(routed);
    renderDialog({ reason_code: "dependency", blocked_on: "pr:merged" });

    await screen.findByText("Need Decision");
    expect(previewWorkflowHandoff).toHaveBeenCalledWith("issue-1", "blocked", undefined, {
      reason_code: "dependency",
      blocked_on: "pr:merged",
    });
  });

  it("shows the server's refusal instead of a retry that cannot help", async () => {
    const { ApiError } = await import("@multica/core/api");
    previewWorkflowHandoff.mockRejectedValue(new ApiError("reason_code dependency requires a live condition wakeup", 400, "Bad Request"));
    renderDialog({ reason_code: "dependency", blocked_on: "pr:merged" });

    expect((await screen.findByRole("alert")).textContent).toContain("requires a live condition wakeup");
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it("previews an uncoded move as before", async () => {
    previewWorkflowHandoff.mockResolvedValue({ ...routed, to_status: "blocked", handler_id: "owner" });
    renderDialog(undefined);

    await screen.findByRole("button", { name: /Move to/ });
    expect(previewWorkflowHandoff).toHaveBeenCalledWith("issue-1", "blocked", undefined);
  });
});
