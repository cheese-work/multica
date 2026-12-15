/**
 * The DM link chip keeps one fixed-width box across pending, resolved and miss,
 * so a pasted DM URL never changes its paragraph's line count when its title
 * arrives (CHE-12720).
 */
import { describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ChatSessionMentionCard } from "./chat-session-mention-card";

let query: { data?: { title: string }; isPending: boolean } = { isPending: true };

vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-query")>()),
  useQuery: () => query,
}));
vi.mock("@multica/core/chat/queries", () => ({ chatSessionOptions: () => ({}) }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws1" }));
vi.mock("@multica/core/paths", () => ({ useWorkspacePaths: () => ({ chat: () => "/acme/chat" }) }));
vi.mock("../../navigation", () => ({
  AppLink: ({ href, children }: { href: string; children: React.ReactNode }) => (
    <a href={href}>{children}</a>
  ),
}));

const renderCard = () =>
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChatSessionMentionCard
        sessionId="s1"
        messageId="m1"
        fallback={<a href="http://x.test/chat?session=s1">raw link</a>}
      />
    </QueryClientProvider>,
  );

describe("ChatSessionMentionCard", () => {
  it("holds a fixed one-line box while the title is pending", () => {
    query = { isPending: true };
    const { container } = renderCard();
    const box = container.querySelector("[aria-busy='true']")!;
    expect(box.className).toContain("w-[min(18rem,100%)]");
    expect(box.textContent).toBe("raw link");
    expect(box.querySelector("[data-testid='dm-chip-icon']")).not.toBeNull();
  });

  it("renders the title in the same fixed-width box once resolved", () => {
    query = { data: { title: "Standup" }, isPending: false };
    const { container } = renderCard();
    expect(container.querySelector("[aria-busy]")).toBeNull();
    const link = screen.getByRole("link");
    expect(link.getAttribute("href")).toBe("/acme/chat?session=s1&message=m1");
    expect(link.querySelector("span")!.className).toContain("w-[min(18rem,100%)]");
    expect(link.textContent).toBe("Standup");
    expect(link.querySelector("[data-testid='dm-chip-icon']")).not.toBeNull();
  });

  it("falls back to the raw link on a miss", () => {
    query = { isPending: false };
    const { container } = renderCard();
    expect(container.querySelector("[aria-busy]")).toBeNull();
    expect(screen.getByRole("link").getAttribute("href")).toBe("http://x.test/chat?session=s1");
    expect(container.textContent).toBe("raw link");
  });
});
