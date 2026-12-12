// @vitest-environment jsdom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import type { SessionReuseStats } from "@multica/core/types";
import enCommon from "../../locales/en/common.json";
import enAgents from "../../locales/en/agents.json";

const getStats = vi.hoisted(() => vi.fn());
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/api", () => ({ api: { getSessionReuseStats: getStats } }));

import { AgentSessionReuse } from "./agent-session-reuse";

const stats = (over: Partial<SessionReuseStats> = {}): SessionReuseStats => ({
  window_hours: 48,
  total: 6,
  reused: 5,
  fresh: 1,
  step_changed: { total: 4, reused: 3, fresh: 1 },
  reasons: { resumed: 5, claude_cache_ttl: 1 },
  ...over,
});

function renderIt() {
  return render(
    <I18nProvider locale="en" resources={{ en: { common: enCommon, agents: enAgents } }}>
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <AgentSessionReuse agentId="agent-1" />
      </QueryClientProvider>
    </I18nProvider>,
  );
}

describe("AgentSessionReuse", () => {
  afterEach(() => {
    cleanup();
    getStats.mockReset();
  });

  it("shows reused, fresh and reused-on-step-change counts for the 48h window", async () => {
    getStats.mockResolvedValue(stats());
    renderIt();
    const el = await screen.findByTestId("agent-session-reuse");
    expect(el).toHaveTextContent("5Reused");
    expect(el).toHaveTextContent("1Fresh");
    expect(el).toHaveTextContent("3/4Reused on step change");
    expect(getStats).toHaveBeenCalledWith({ agentId: "agent-1", hours: 48 });
  });

  it("says so when no decision was recorded in the window", async () => {
    getStats.mockResolvedValue(
      stats({ total: 0, reused: 0, fresh: 0, step_changed: { total: 0, reused: 0, fresh: 0 }, reasons: {} }),
    );
    renderIt();
    expect(await screen.findByText("No session reuse decisions in the last 48 hours.")).toBeTruthy();
    expect(screen.queryByTestId("agent-session-reuse")).toBeNull();
  });
});
