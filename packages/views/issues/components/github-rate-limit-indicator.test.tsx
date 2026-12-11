import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen } from "@testing-library/react";
import type { GitHubRateLimitResume } from "@multica/core/types";
import { GitHubRateLimitResumeListSchema } from "@multica/core/api/schemas";
import { renderWithI18n } from "../../test/i18n";
import { GitHubRateLimitIndicator, formatResetClock } from "./github-rate-limit-indicator";

let rows: GitHubRateLimitResume[] = [];
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/issues/wakeups", () => ({ githubRateLimitResumesOptions: () => ({ queryKey: ["resumes"] }) }));
vi.mock("@tanstack/react-query", () => ({
  useQuery: ({ select }: { select: (r: GitHubRateLimitResume[]) => unknown }) => ({ data: select(rows) }),
}));
vi.mock("../../common/use-viewing-timezone", () => ({ useViewingTimezone: () => "UTC" }));

beforeEach(() => {
  rows = [];
});

describe("GitHubRateLimitIndicator", () => {
  it("names the reset time of the issue that waits, in both the row and header variants", () => {
    rows = [{ issue_id: "i1", reset_at: "2026-12-11T09:05:00Z", wake_at: "2026-12-11T09:05:30Z" }];
    const row = renderWithI18n(<GitHubRateLimitIndicator issueId="i1" variant="row" />);
    expect(screen.getByTestId("github-rate-limit-indicator")).toHaveTextContent("Waiting for GitHub rate limit reset (09:05)");
    row.unmount();
    renderWithI18n(<GitHubRateLimitIndicator issueId="i1" variant="header" />);
    expect(screen.getByTestId("github-rate-limit-indicator")).toHaveTextContent("Waiting for GitHub rate limit reset (09:05)");
  });

  it("shows nothing for an issue with no pending resume", () => {
    rows = [{ issue_id: "other", reset_at: "2026-12-11T09:05:00Z", wake_at: "2026-12-11T09:05:30Z" }];
    renderWithI18n(<GitHubRateLimitIndicator issueId="i1" variant="row" />);
    expect(screen.queryByTestId("github-rate-limit-indicator")).toBeNull();
  });

  it("reads the clock in the viewer's time zone", () => {
    expect(formatResetClock("2026-12-11T23:05:00Z", "Asia/Bangkok")).toBe("06:05");
    expect(formatResetClock("2026-12-11T00:00:00Z", "UTC")).toBe("00:00");
  });
});

describe("GitHubRateLimitResumeListSchema", () => {
  it("keeps good rows and drops a malformed one instead of failing the list", () => {
    const parsed = GitHubRateLimitResumeListSchema.parse([
      { issue_id: "a", reset_at: "2026-12-11T09:05:00Z", wake_at: "2026-12-11T09:05:30Z" },
      { issue_id: "b", reset_at: "not a time", wake_at: "2026-12-11T09:05:30Z" },
      { nope: true },
    ]);
    expect(parsed.map((r) => r.issue_id)).toEqual(["a"]);
  });

  it("does not parse a non-list, so the caller falls back to none waiting", () => {
    expect(GitHubRateLimitResumeListSchema.safeParse({ error: "x" }).success).toBe(false);
  });
});
