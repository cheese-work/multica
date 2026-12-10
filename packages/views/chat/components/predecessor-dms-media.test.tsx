import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { MediaSourceProvider } from "../../media/media-context";

const mocks = vi.hoisted(() => ({ useInfiniteQuery: vi.fn() }));
vi.mock("@tanstack/react-query", async (original) => ({ ...await original<object>(), useInfiniteQuery: mocks.useInfiniteQuery }));
vi.mock("@multica/core/workspace/hooks", () => ({ useActorName: () => ({ getActorName: () => "Agent" }) }));
vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => null }));
vi.mock("../../i18n", () => ({ useT: () => ({ t: () => "Earlier DM" }) }));
vi.mock("./chat-annotation-context", () => ({ useChatAnnotationScope: () => ({ registerSource: undefined }) }));
vi.mock("../../rich-content", async () => {
  const { useMediaSource } = await import("../../media/media-context");
  return {
    RichContent: () => {
      const source = useMediaSource();
      return <div data-testid="rich-content" data-source-id={source?.id} data-source-type={source?.type} />;
    },
  };
});

import { PredecessorDms } from "./predecessor-dms";

describe("PredecessorDms media source", () => {
  beforeEach(() => {
    mocks.useInfiniteQuery.mockReturnValue({
      data: { pages: [{ messages: [{ id: "message-1", role: "assistant", content: "hello" }] }] },
      isLoading: false,
      hasNextPage: false,
      isFetchingNextPage: false,
      fetchNextPage: vi.fn(),
    });
  });

  it("scopes media links to the predecessor session", () => {
    render(
      <MediaSourceProvider source={{ type: "chats", id: "successor-session" }}>
        <PredecessorDms sessions={[{
          id: "predecessor-session",
          agent_id: "agent-1",
          title: "Prior session",
          last_message: null,
        } as never]} />
      </MediaSourceProvider>,
    );

    fireEvent.click(screen.getByRole("button", { name: /Prior session/ }));
    expect(screen.getByTestId("rich-content")).toHaveAttribute("data-source-type", "chats");
    expect(screen.getByTestId("rich-content")).toHaveAttribute("data-source-id", "predecessor-session");
  });
});
