import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import type { CIRerunReceipt } from "@multica/core/types";
import enCommon from "../../locales/en/common.json";
import enIssues from "../../locales/en/issues.json";

const TEST_RESOURCES = { en: { common: enCommon, issues: enIssues } };

let mockReceipts: CIRerunReceipt[] = [];
let queryFails = false;
vi.mock("@multica/core/github/queries", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/github/queries")>()),
  issueCIRerunReceiptsOptions: (issueId: string) => ({
    queryKey: ["github", "pull-requests", "ci-rerun-receipts", issueId],
    queryFn: async () => {
      if (queryFails) throw new Error("Offline");
      return { receipts: mockReceipts };
    },
  }),
}));

import { CIRerunReceiptsSection } from "./ci-rerun-receipts-section";

function receipt(over: Partial<CIRerunReceipt>): CIRerunReceipt {
  return {
    id: "r1",
    issue_id: "issue-1",
    task_id: "task-1",
    repo: "acme/app",
    pr: 42,
    head_sha: "0123456789abcdef",
    run_id: 9001,
    attempt: 2,
    state: "started",
    outcome: "",
    reason: "",
    started_at: new Date().toISOString(),
    closed_at: null,
    ...over,
  };
}

function renderSection() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider resources={TEST_RESOURCES} locale="en">
        <CIRerunReceiptsSection issueId="issue-1" />
      </I18nProvider>
    </QueryClientProvider>,
  );
}

describe("CIRerunReceiptsSection (CHE-12699)", () => {
  beforeEach(() => {
    mockReceipts = [];
    queryFails = false;
  });

  it("renders nothing while the issue has no rerun receipt", async () => {
    const { container } = renderSection();
    await waitFor(() => expect(container).toBeEmptyDOMElement());
  });

  it("renders nothing when the read fails", async () => {
    queryFails = true;
    const { container } = renderSection();
    await new Promise((r) => setTimeout(r, 20));
    expect(container).toBeEmptyDOMElement();
  });

  it.each([
    ["started", "Rerun started"],
    ["completed", "Rerun completed"],
    ["refused", "Rerun refused"],
    ["unknown", "Outcome unknown"],
  ] as const)("shows a %s receipt", async (state, label) => {
    mockReceipts = [
      receipt({
        state,
        outcome: state === "completed" ? "rerun" : state === "started" ? "" : state,
        reason: state === "refused" ? "Rerun budget used up for this PR" : "",
        closed_at: state === "started" ? null : new Date().toISOString(),
      }),
    ];
    renderSection();
    expect(await screen.findByText(label)).toBeInTheDocument();
    const row = screen.getByTestId("ci-rerun-receipt-row");
    expect(row).toHaveAttribute("data-state", state);
    expect(row).toHaveTextContent("acme/app#42");
    expect(row).toHaveTextContent("Run 9001 · attempt 2");
    expect(row).toHaveTextContent("0123456");
  });

  it("shows the refusal reason only on a refused receipt", async () => {
    mockReceipts = [
      receipt({ id: "r1", state: "refused", outcome: "refused", reason: "Rerun budget used up for this PR", closed_at: new Date().toISOString() }),
      receipt({ id: "r2", state: "completed", outcome: "rerun", closed_at: new Date().toISOString() }),
    ];
    renderSection();
    const reasons = await screen.findAllByText("Reason: Rerun budget used up for this PR");
    expect(reasons).toHaveLength(1);
  });

  it("tells a reader to check GitHub when the outcome is unknown", async () => {
    mockReceipts = [receipt({ state: "unknown", outcome: "unknown", closed_at: new Date().toISOString() })];
    renderSection();
    expect(await screen.findByText("The rerun may have started. Check the run on GitHub.")).toBeInTheDocument();
  });

  it("counts receipts on the collapsed header and keeps newest first", async () => {
    mockReceipts = [
      receipt({ id: "new", attempt: 3, state: "completed", outcome: "rerun", closed_at: new Date().toISOString() }),
      receipt({ id: "old", attempt: 2, state: "refused", outcome: "refused", reason: "x", closed_at: new Date().toISOString() }),
    ];
    renderSection();
    const rows = await screen.findAllByTestId("ci-rerun-receipt-row");
    expect(rows[0]).toHaveTextContent("attempt 3");
    expect(rows[1]).toHaveTextContent("attempt 2");
    const toggle = screen.getByRole("button", { name: /CI reruns/ });
    fireEvent.click(toggle);
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(screen.getByText("2")).toBeInTheDocument();
  });
});
