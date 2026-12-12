import { describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";

const query = vi.fn();
vi.mock("@tanstack/react-query", () => ({ useQuery: () => query() }));
vi.mock("@multica/core/chat/queries", () => ({ chatSessionOptions: () => ({}) }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/paths", () => ({ useWorkspacePaths: () => ({ chat: () => "/chat" }) }));
vi.mock("../../navigation", () => ({
  AppLink: ({ children, href }: { children: React.ReactNode; href: string }) => <a href={href}>{children}</a>,
}));

import { ChatSessionMentionCard } from "./chat-session-mention-card";

const renderCard = () =>
  render(<ChatSessionMentionCard sessionId="s1" fallback={<a href="/x">raw link</a>} />);

describe("ChatSessionMentionCard leading icon", () => {
  it("shows the icon when loaded", () => {
    query.mockReturnValue({ data: { title: "My DM" } });
    renderCard();
    expect(screen.getByText("My DM")).toBeTruthy();
    expect(screen.getByTestId("dm-chip-icon")).toBeTruthy();
  });
  it("keeps the icon while loading", () => {
    query.mockReturnValue({ data: undefined });
    renderCard();
    expect(screen.getByText("raw link")).toBeTruthy();
    expect(screen.getByTestId("dm-chip-icon")).toBeTruthy();
  });
  it("keeps the icon when not found", () => {
    query.mockReturnValue({ data: undefined, isError: true });
    renderCard();
    expect(screen.getByText("raw link")).toBeTruthy();
    expect(screen.getByTestId("dm-chip-icon")).toBeTruthy();
  });
});
