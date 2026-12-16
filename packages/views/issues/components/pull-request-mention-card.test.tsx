import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { IssuePullRequestSummary } from "@multica/core/types";
import { PullRequestMentionCard } from "./pull-request-mention-card";

let summaries: Record<string, IssuePullRequestSummary[]> | "pending" = {};

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/github", () => ({
  issuePullRequestSummariesOptions: () => ({
    queryKey: ["pr-summaries-test"],
    queryFn: () => (summaries === "pending" ? new Promise(() => {}) : Promise.resolve(summaries)),
  }),
}));

const pr = (over: Partial<IssuePullRequestSummary>): IssuePullRequestSummary => ({
  issue_id: "i1", id: "p1", provider: "github", repo_owner: "cheese-work", repo_name: "multica",
  number: 5, title: "feat: add chip", state: "merged", html_url: "https://github.com/cheese-work/multica/pull/5",
  ...over,
});

function renderChip(number = 5) {
  const qc = new QueryClient();
  return render(
    <QueryClientProvider client={qc}>
      <PullRequestMentionCard
        href={`https://github.com/cheese-work/multica/pull/${number}`}
        pr={{ owner: "cheese-work", repo: "multica", number }}
      />
    </QueryClientProvider>,
  );
}

describe("PullRequestMentionCard", () => {
  it("known PR: state and title", async () => {
    summaries = { i1: [pr({})] };
    renderChip();
    expect(await screen.findByText("feat: add chip")).toBeTruthy();
    expect(screen.getByTestId("pull-request-chip").getAttribute("data-state")).toBe("merged");
    expect(screen.getByTestId("pull-request-chip").getAttribute("href")).toBe(
      "https://github.com/cheese-work/multica/pull/5",
    );
  });
  it("unknown PR: neutral chip with owner/repo#N", async () => {
    summaries = { i1: [pr({})] };
    renderChip(99);
    await waitFor(() =>
      expect(screen.getByTestId("pull-request-chip").getAttribute("data-state")).toBe("unknown"),
    );
    expect(screen.getByText("cheese-work/multica#99")).toBeTruthy();
  });
  it("loading: neutral chip, busy", () => {
    summaries = "pending";
    renderChip();
    const chip = screen.getByTestId("pull-request-chip");
    expect(chip.getAttribute("data-state")).toBe("loading");
    expect(chip.getAttribute("aria-busy")).toBe("true");
    expect(screen.getByText("cheese-work/multica#5")).toBeTruthy();
  });
});
