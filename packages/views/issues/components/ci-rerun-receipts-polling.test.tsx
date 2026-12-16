import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import type { CIRerunReceipt } from "@multica/core/types";
import enCommon from "../../locales/en/common.json";
import enIssues from "../../locales/en/issues.json";

// The real `issueCIRerunReceiptsOptions`: only the API client is replaced.
const apiMock = vi.hoisted(() => ({ listIssueCIRerunReceipts: vi.fn() }));
vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: apiMock,
}));

import { CIRerunReceiptsSection } from "./ci-rerun-receipts-section";

const started: CIRerunReceipt = {
  id: "r1", issue_id: "issue-1", task_id: "t1", repo: "acme/app", pr: 42, head_sha: "0123456789ab",
  run_id: 9001, attempt: 2, state: "started", outcome: "", reason: "",
  started_at: "2026-12-16T00:00:00Z", closed_at: null,
};
const refused: CIRerunReceipt = {
  ...started, state: "refused", outcome: "refused", reason: "Rerun budget used up", closed_at: "2026-12-16T00:00:20Z",
};

describe("CIRerunReceiptsSection polling (CHE-12699)", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    apiMock.listIssueCIRerunReceipts.mockReset();
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it("refreshes a started receipt every 15 s, shows the terminal state, then stops polling", async () => {
    apiMock.listIssueCIRerunReceipts
      .mockResolvedValueOnce({ receipts: [started] })
      .mockResolvedValue({ receipts: [refused] });
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <I18nProvider resources={{ en: { common: enCommon, issues: enIssues } }} locale="en">
          <CIRerunReceiptsSection issueId="issue-1" />
        </I18nProvider>
      </QueryClientProvider>,
    );

    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(screen.getByText("Rerun started")).toBeInTheDocument();
    expect(apiMock.listIssueCIRerunReceipts).toHaveBeenCalledTimes(1);

    await act(async () => { await vi.advanceTimersByTimeAsync(14_000); });
    expect(apiMock.listIssueCIRerunReceipts).toHaveBeenCalledTimes(1);

    await act(async () => { await vi.advanceTimersByTimeAsync(1_500); });
    expect(apiMock.listIssueCIRerunReceipts).toHaveBeenCalledTimes(2);
    expect(screen.getByText("Rerun refused")).toBeInTheDocument();
    expect(screen.getByText("Reason: Rerun budget used up")).toBeInTheDocument();
    expect(screen.queryByText("Rerun started")).not.toBeInTheDocument();

    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(apiMock.listIssueCIRerunReceipts).toHaveBeenCalledTimes(2);
  });
});
