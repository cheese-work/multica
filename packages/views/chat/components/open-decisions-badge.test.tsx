import type { ReactNode } from "react";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { I18nProvider } from "@multica/core/i18n/react";
import type { OpenDecisionRequest } from "@multica/core/types";
import enChat from "../../locales/en/chat.json";

const listOpen = vi.hoisted(() => vi.fn());
vi.mock("@multica/core/paths", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/paths")>()),
  useWorkspaceSlug: () => "test-ws",
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
const getCounts = vi.hoisted(() => vi.fn());
const listDelegated = vi.hoisted(() => vi.fn());
const archiveStale = vi.hoisted(() => vi.fn());
const role = vi.hoisted(() => ({ value: "owner" as string | null }));
vi.mock("@multica/core/api", () => ({
  api: { listOpenDecisionRequests: listOpen, listDelegatedDecisions: listDelegated, getOpenDecisionCounts: getCounts, archiveStaleDecisions: archiveStale },
}));
vi.mock("@multica/core/permissions", () => ({ useCurrentMember: () => ({ role: role.value }) }));
vi.mock("../../navigation", () => ({
  AppLink: ({ children, href, ...rest }: { children: ReactNode; href: string }) => (
    <a href={href} {...rest}>{children}</a>
  ),
}));

import { OpenDecisionsBadge } from "./open-decisions-badge";

const request = (id: string, overrides: Partial<OpenDecisionRequest> = {}): OpenDecisionRequest => ({
  id,
  issue_id: `issue-${id}`,
  issue_identifier: `CHE-${id}`,
  asking_agent_id: "agent-1",
  asking_agent_name: "Alpha",
  ask: `**Decision**\nPick option ${id}?`,
  escalation_class: "reversible",
  created_at: "2026-11-11T10:00:00Z",
  chat_session_id: `session-${id}`,
  message_id: null,
  source_comment_id: "c-1",
  ...overrides,
});

function renderBadge() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>
      <I18nProvider locale="en" resources={{ en: { chat: enChat } }}>{children}</I18nProvider>
    </QueryClientProvider>
  );
  return render(<OpenDecisionsBadge />, { wrapper });
}

describe("OpenDecisionsBadge", () => {
  beforeEach(() => {
    listOpen.mockReset();
    getCounts.mockReset().mockResolvedValue({ active: 2, paused_parked: 3, total: 5, delegated: 0 });
    archiveStale.mockReset();
    listDelegated.mockReset().mockResolvedValue([]);
    role.value = "owner";
  });

  it("renders nothing while no decision is open", async () => {
    listOpen.mockResolvedValue([]);
    const { container } = renderBadge();
    await Promise.resolve();
    expect(container).toBeEmptyDOMElement();
  });

  it("is a button, not a link, so a click cannot navigate away from the DM", async () => {
    listOpen.mockResolvedValue([request("1"), request("2")]);
    renderBadge();
    const badge = await screen.findByRole("button", { name: /2 decisions need you/i });
    expect(screen.queryByRole("link")).toBeNull();
    expect(badge).toBeInTheDocument();
  });

  it("shows a count pill on narrow containers while the full sentence stays its accessible name", async () => {
    listOpen.mockResolvedValue([request("1"), request("2")]);
    renderBadge();
    const badge = await screen.findByRole("button", { name: "2 decisions need you" });
    const pill = within(badge).getByTestId("open-decisions-badge-compact");
    expect(pill).toHaveTextContent("2");
    expect(pill).toHaveAttribute("aria-hidden", "true");
    // The sentence is the wide-container variant of the same chip.
    expect(within(badge).getByText("2 decisions need you")).toHaveClass("hidden", "@5xl:inline");
  });

  it("opens a list of the decisions, each row linking to its DM message", async () => {
    listOpen.mockResolvedValue([
      request("1", { message_id: "m-1" }),
      request("2", { created_at: "2026-11-11T11:00:00Z" }),
    ]);
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: /2 decisions need you/i }));
    const links = await screen.findAllByRole("link");
    expect(links.map((l) => l.getAttribute("href"))).toEqual([
      "/test-ws/chat?session=session-1&message=m-1",
      "/test-ws/chat?session=session-2",
    ]);
    expect(within(links[0]!).getByText("Pick option 1?")).toBeInTheDocument();
  });

  it("badge counts the active scope; the Paused / Parked tab lists the rest", async () => {
    listOpen.mockImplementation(async (scope: string) =>
      scope === "paused_parked" ? [request("9")] : [request("1"), request("2")]);
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: /2 decisions need you/i }));
    fireEvent.click(await screen.findByRole("tab", { name: /Paused \/ Parked \(3\)/ }));
    const links = await screen.findAllByRole("link");
    expect(links.map((l) => l.getAttribute("href"))).toEqual(["/test-ws/chat?session=session-9"]);
    expect(listOpen).toHaveBeenCalledWith("paused_parked");
  });

  it("Leader-delegated filter lists asks the leader handles, linking to the issue comment", async () => {
    listOpen.mockResolvedValue([request("1"), request("2")]);
    listDelegated.mockResolvedValue([{
      id: "d-1", issue_id: "issue-7", issue_identifier: "CHE-7", asking_agent_id: "agent-1", asking_agent_name: "Alpha",
      leader_agent_id: "leader-1", leader_agent_name: "Lead", escalation_class: "reversible",
      ask: "**Decision**\nSplit the round?", source_comment_id: "c-9", created_at: "2026-11-11T10:00:00Z",
    }]);
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: /2 decisions need you/i }));
    expect(listDelegated).not.toHaveBeenCalled();
    fireEvent.click(await screen.findByRole("tab", { name: "Leader-delegated" }));
    const links = await screen.findAllByRole("link");
    expect(links.map((l) => l.getAttribute("href"))).toEqual(["/test-ws/issues/CHE-7#comment-c-9"]);
    expect(within(links[0]!).getByText("Split the round?")).toBeInTheDocument();
    expect(within(links[0]!).getByText("Handled by Lead")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: "Human / CHE-584" }));
    expect((await screen.findAllByRole("link")).map((l) => l.getAttribute("href"))).toEqual([
      "/test-ws/chat?session=session-1", "/test-ws/chat?session=session-2",
    ]);
  });

  const delegatedRow = (id: string, createdAt: string) => ({
    id, issue_id: `issue-${id}`, issue_identifier: `CHE-${id}`, asking_agent_id: "agent-1", asking_agent_name: "Alpha",
    leader_agent_id: "leader-1", leader_agent_name: "Lead", escalation_class: "reversible",
    ask: `**Decision**\nSplit round ${id}?`, source_comment_id: `c-${id}`, created_at: createdAt,
  });

  it("stays reachable with no human card when asks were delegated recently, and opens on that list", async () => {
    getCounts.mockResolvedValue({ active: 0, paused_parked: 0, total: 0, delegated: 4 });
    listOpen.mockResolvedValue([]);
    listDelegated.mockResolvedValue([delegatedRow("7", "2026-12-10T04:00:00Z")]);
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: "Leader-delegated: 4" }));
    const links = await screen.findAllByRole("link");
    expect(links.map((l) => l.getAttribute("href"))).toEqual(["/test-ws/issues/CHE-7#comment-c-7"]);
    expect(screen.getByRole("tab", { name: "Leader-delegated", selected: true })).toBeInTheDocument();
  });

  it("pages the delegated list past the first screen by the last row's cursor", async () => {
    getCounts.mockResolvedValue({ active: 0, paused_parked: 0, total: 0, delegated: 60 });
    listOpen.mockResolvedValue([]);
    const first = Array.from({ length: 50 }, (_, i) => delegatedRow(`a${i}`, `2026-12-10T04:${String(59 - i).padStart(2, "0")}:00Z`));
    listDelegated.mockImplementation(async (page: { before?: { id: string } }) =>
      page.before ? [delegatedRow("b1", "2026-12-09T00:00:00Z")] : first);
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: "Leader-delegated: 60" }));
    expect(await screen.findAllByRole("link")).toHaveLength(50);
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await vi.waitFor(() => expect(screen.getAllByRole("link")).toHaveLength(51));
    expect(listDelegated).toHaveBeenLastCalledWith({ before: { created_at: first[49]!.created_at, id: "a49" }, limit: 50 });
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  });

  it("owner previews the count, confirms, and archives stale cards", async () => {
    listOpen.mockResolvedValue([request("1"), request("2")]);
    archiveStale.mockImplementation(async (input: { dryRun?: boolean }) =>
      ({ scope: "paused_parked", count: 3, archived: input.dryRun ? 0 : 3, dry_run: !!input.dryRun, reason: "r", ids: ["a", "b", "c"], failed_ids: [] }));
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: /2 decisions need you/i }));
    fireEvent.click(await screen.findByRole("tab", { name: /Paused/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Archive stale cards" }));
    expect(await screen.findByText(/Open cards from paused or parked work to cancel: 3/)).toBeInTheDocument();
    expect(archiveStale).toHaveBeenCalledWith({ scope: "paused_parked", dryRun: true });
    fireEvent.click(screen.getByRole("button", { name: "Archive 3" }));
    await vi.waitFor(() => expect(archiveStale).toHaveBeenCalledWith({ scope: "paused_parked", expectedIds: ["a", "b", "c"] }));
  });

  it("stays reachable with zero active cards while stale ones remain, and offers archive", async () => {
    getCounts.mockResolvedValue({ active: 0, paused_parked: 3, total: 3, delegated: 0 });
    listOpen.mockImplementation(async (scope: string) => (scope === "paused_parked" ? [request("9")] : []));
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: /0 decisions need you/i }));
    fireEvent.click(await screen.findByRole("tab", { name: /Paused \/ Parked \(3\)/ }));
    expect(await screen.findAllByRole("link")).toHaveLength(1);
    expect(await screen.findByRole("button", { name: "Archive stale cards" })).toBeInTheDocument();
  });

  it("hides the archive button from non owner/admin members", async () => {
    role.value = "member";
    listOpen.mockResolvedValue([request("1")]);
    renderBadge();
    fireEvent.click(await screen.findByRole("button", { name: /1 decision needs you/i }));
    fireEvent.click(await screen.findByRole("tab", { name: /Paused/ }));
    expect(screen.queryByRole("button", { name: "Archive stale cards" })).toBeNull();
  });
});
