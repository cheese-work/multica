import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import type { GitHubRateLimitResponse } from "@multica/core/types";
import enCommon from "../../locales/en/common.json";
import enSettings from "../../locales/en/settings.json";

const mockGetRateLimit = vi.hoisted(() => vi.fn());

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "workspace-1" }));
vi.mock("@multica/core/api", () => ({ api: { getGitHubRateLimit: mockGetRateLimit } }));

import { GitHubRateLimitRows } from "./github-rate-limit-rows";

const TEST_RESOURCES = { en: { common: enCommon, settings: enSettings } };

function Wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={client}>
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        {children}
      </I18nProvider>
    </QueryClientProvider>
  );
}

function respond(body: Partial<GitHubRateLimitResponse>) {
  mockGetRateLimit.mockResolvedValue({ configured: true, installations: [], callers: [], ...body });
}

beforeEach(() => vi.clearAllMocks());

describe("GitHubRateLimitRows", () => {
  it("shows requests left, the throttled state and the top callers", async () => {
    respond({
      installations: [
        {
          account_login: "cheese-work",
          observed: true,
          remaining: 216,
          limit: 5600,
          reset_at: "2026-12-10T12:30:00Z",
          floor: 560,
          throttled: true,
        },
      ],
      callers: [
        { class: "pulls", network: 1200, not_modified: 40, deduped: 0, shed: 0 },
        { class: "actions/runs", network: 300, not_modified: 0, deduped: 0, shed: 0 },
        { class: "rules", network: 0, not_modified: 90, deduped: 0, shed: 0 },
      ],
    });
    render(<GitHubRateLimitRows />, { wrapper: Wrapper });

    expect(await screen.findByText(/216 of 5,600 requests left/)).toBeInTheDocument();
    expect(screen.getByText("Throttled")).toBeInTheDocument();
    expect(screen.getByText(/Background reads are paused/)).toBeInTheDocument();
    // Only families that spent quota are listed, busiest first.
    expect(screen.getByText("Requests that spent quota: pulls 1,200, actions/runs 300")).toBeInTheDocument();
  });

  it("shows the GraphQL bucket and flags it throttled on its own", async () => {
    respond({
      installations: [
        {
          account_login: "cheese-work", observed: true, remaining: 5000, limit: 5600,
          reset_at: "2026-12-10T12:30:00Z", floor: 560, throttled: false,
          graphql: { remaining: 120, limit: 5000, reset_at: "2026-12-10T12:30:00Z", floor: 500, throttled: true },
        },
      ],
    });
    render(<GitHubRateLimitRows />, { wrapper: Wrapper });

    expect(await screen.findByText("GraphQL: 120 of 5,000 requests left")).toBeInTheDocument();
    expect(screen.getByText("Throttled")).toBeInTheDocument();
  });

  it("stays quiet and unthrottled while quota is healthy", async () => {
    respond({
      installations: [
        { account_login: "cheese-work", observed: true, remaining: 5000, limit: 5600, reset_at: "2026-12-10T12:30:00Z", floor: 560, throttled: false },
      ],
    });
    render(<GitHubRateLimitRows />, { wrapper: Wrapper });

    expect(await screen.findByText(/5,000 of 5,600 requests left/)).toBeInTheDocument();
    expect(screen.queryByText("Throttled")).not.toBeInTheDocument();
  });

  it("says so when the server has made no GitHub call yet", async () => {
    respond({
      installations: [
        { account_login: "cheese-work", observed: false, remaining: 0, limit: 0, reset_at: null, floor: 0, throttled: false },
      ],
    });
    render(<GitHubRateLimitRows />, { wrapper: Wrapper });

    expect(await screen.findByText("No GitHub calls since the server started.")).toBeInTheDocument();
  });

  it("renders nothing when GitHub is not configured", async () => {
    respond({ configured: false });
    const { container } = render(<GitHubRateLimitRows />, { wrapper: Wrapper });
    await vi.waitFor(() => expect(mockGetRateLimit).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });
});
