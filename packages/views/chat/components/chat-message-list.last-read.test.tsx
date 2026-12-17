import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { forwardRef, useImperativeHandle, type ReactElement } from "react";
import { I18nProvider } from "@multica/core/i18n/react";
import { WorkspaceSlugProvider } from "@multica/core/paths";
import type { ChatMessage } from "@multica/core/types";
import { NavigationProvider } from "../../navigation";
import enChat from "../../locales/en/chat.json";
import enEditor from "../../locales/en/editor.json";

const scrollToIndex = vi.fn();
const virtuosoProps: { initialTopMostItemIndex?: unknown } = {};

// Real Virtuoso renders no rows under jsdom; this stub renders every row with
// `data-item-index`, records where the list was told to open, and keeps the
// imperative scrollToIndex.
vi.mock("react-virtuoso", () => ({
  Virtuoso: forwardRef(function VirtuosoStub(
    {
      data,
      itemContent,
      firstItemIndex = 0,
      initialTopMostItemIndex,
    }: {
      data: unknown[];
      itemContent: (i: number, item: unknown) => ReactElement;
      firstItemIndex?: number;
      initialTopMostItemIndex?: unknown;
    },
    ref,
  ) {
    virtuosoProps.initialTopMostItemIndex = initialTopMostItemIndex;
    useImperativeHandle(ref, () => ({ scrollToIndex }));
    return (
      <div>
        {data.map((item, i) => (
          <div key={i} data-item-index={i}>
            {itemContent(firstItemIndex + i, item)}
          </div>
        ))}
      </div>
    );
  }),
}));
vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));
vi.mock("@multica/core/workspace/hooks", () => ({ useActorName: () => ({ getActorName: () => "Terra" }) }));

import { ChatMessageList } from "./chat-message-list";

const SESSION = "22222222-2222-4222-8222-222222222222";
const CURSOR = "2026-10-13T00:01:30Z";

function message(i: number, role: "assistant" | "user" = "assistant"): ChatMessage {
  return {
    id: `m${i}`, chat_session_id: SESSION, role, content: `message ${i}`,
    task_id: null, created_at: `2026-10-13T00:0${i}:00Z`,
  } as ChatMessage;
}

// m0 and m1 are read; m2 is the first unread reply; m3 follows it.
const MESSAGES = [message(0), message(1, "user"), message(2), message(3)];

// jsdom has no layout: the scroller spans 0..100px and each row is 40px tall at
// 50px pitch, shifted up by the current scroll offset.
let scrollTop = 0;
function stubLayout() {
  vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
    const row = this.closest("[data-item-index]");
    if (!row) return { top: 0, bottom: 100, height: 100 } as DOMRect;
    const top = Number(row.getAttribute("data-item-index")) * 50 - scrollTop;
    return { top, bottom: top + 40, height: 40 } as DOMRect;
  });
}

function tree(props: Partial<React.ComponentProps<typeof ChatMessageList>>) {
  return (
    <I18nProvider locale="en" resources={{ en: { chat: enChat, editor: enEditor } }}>
      <WorkspaceSlugProvider slug="acme">
        <NavigationProvider value={{ push: vi.fn(), replace: vi.fn(), back: vi.fn(), pathname: "/acme/chat", searchParams: new URLSearchParams(), hash: "", getShareableUrl: (path) => path }}>
          <QueryClientProvider client={new QueryClient()}>
            <ChatMessageList sessionId={SESSION} messages={MESSAGES} pendingTask={null} availability="online" {...props} />
          </QueryClientProvider>
        </NavigationProvider>
      </WorkspaceSlugProvider>
    </I18nProvider>
  );
}

function scrollTo(top: number) {
  scrollTop = top;
  const scroller = document.querySelector("[data-tab-scroll-root]")!;
  act(() => {
    fireEvent.scroll(scroller);
  });
}

const button = () => document.querySelector<HTMLElement>("[data-jump-to-last-read]");

describe("ChatMessageList last-read divider and jump", () => {
  beforeEach(() => {
    scrollTop = 0;
    stubLayout();
  });
  afterEach(() => {
    vi.restoreAllMocks();
    scrollToIndex.mockReset();
    virtuosoProps.initialTopMostItemIndex = undefined;
  });

  it("draws one horizontal divider right above the first unread reply", () => {
    render(tree({ entryLastReadAt: CURSOR }));
    const dividers = document.querySelectorAll("[data-last-read-divider]");
    expect(dividers).toHaveLength(1);
    const divider = dividers[0]!;
    expect(divider.getAttribute("role")).toBe("separator");
    expect(divider).toHaveAccessibleName("Last read");
    const row = divider.closest("[data-message-id]")!;
    expect(row.getAttribute("data-message-id")).toBe("m2");
    // Above the message body in the same row.
    expect(row.textContent).toContain("message 2");
    expect(row.firstElementChild).toBe(divider);
  });

  it("opens at the first unread reply instead of the live end", async () => {
    render(tree({ entryLastReadAt: CURSOR }));
    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: 2, align: "start", offset: -16 });
    await waitFor(() =>
      expect(scrollToIndex).toHaveBeenCalledWith(expect.objectContaining({ index: 2, align: "start" })),
    );
  });

  it("opens a DM with no unread replies at the live end, with no divider or button", async () => {
    render(tree({ entryLastReadAt: null }));
    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: "LAST", align: "end" });
    scrollTo(0);
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(document.querySelector("[data-last-read-divider]")).toBeNull();
    expect(button()).toBeNull();
    expect(scrollToIndex).not.toHaveBeenCalled();
  });

  it("shows no button while the divider is in view", async () => {
    scrollTop = 100; // row 2 is at the top of the viewport
    render(tree({ entryLastReadAt: CURSOR }));
    await waitFor(() => expect(scrollToIndex).toHaveBeenCalled());
    scrollTo(100);
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(button()).toBeNull();
  });

  it("offers a jump back, pointing down, when the reader scrolls above the divider", async () => {
    scrollTop = 100;
    render(tree({ entryLastReadAt: CURSOR }));
    await waitFor(() => expect(scrollToIndex).toHaveBeenCalled());
    scrollTo(0); // row 2 now sits at 100px, below the 0..100 viewport
    await waitFor(() => expect(button()).not.toBeNull());
    expect(button()).toHaveTextContent("Jump to last read");
    expect(button()!.getAttribute("data-direction")).toBe("below");

    scrollToIndex.mockClear();
    fireEvent.click(button()!);
    expect(scrollToIndex).toHaveBeenCalledWith(expect.objectContaining({ index: 2, align: "start" }));

    scrollTo(100);
    await waitFor(() => expect(button()).toBeNull());
  });

  it("points up when the reader has scrolled past the divider", async () => {
    scrollTop = 100;
    render(tree({ entryLastReadAt: CURSOR }));
    await waitFor(() => expect(scrollToIndex).toHaveBeenCalled());
    scrollTo(160); // row 2 spans -60..-20
    await waitFor(() => expect(button()?.getAttribute("data-direction")).toBe("above"));
  });

  it("drops the divider and button once the reader sends a message", async () => {
    scrollTop = 100;
    const view = render(tree({ entryLastReadAt: CURSOR }));
    await waitFor(() => expect(scrollToIndex).toHaveBeenCalled());
    scrollTo(0);
    await waitFor(() => expect(button()).not.toBeNull());

    view.rerender(tree({ entryLastReadAt: CURSOR, messages: [...MESSAGES, message(4, "user")] }));
    await waitFor(() => expect(document.querySelector("[data-last-read-divider]")).toBeNull());
    await waitFor(() => expect(button()).toBeNull());
  });

  it("keeps the divider when a new assistant reply streams in", async () => {
    const view = render(tree({ entryLastReadAt: CURSOR }));
    view.rerender(tree({ entryLastReadAt: CURSOR, messages: [...MESSAGES, message(4)] }));
    const dividers = document.querySelectorAll("[data-last-read-divider]");
    expect(dividers).toHaveLength(1);
    expect(dividers[0]!.closest("[data-message-id]")!.getAttribute("data-message-id")).toBe("m2");
  });

  it("fetches older pages until the cursor is found before placing the divider", async () => {
    const onLoadOlderMessages = vi.fn();
    const newest = [message(2), message(3)]; // both after the cursor
    const view = render(tree({ entryLastReadAt: CURSOR, messages: newest, hasOlderMessages: true, onLoadOlderMessages }));
    await waitFor(() => expect(onLoadOlderMessages).toHaveBeenCalled());
    // The boundary may sit on an older page: no divider on the wrong row, no scroll yet.
    expect(document.querySelector("[data-last-read-divider]")).toBeNull();
    expect(scrollToIndex).not.toHaveBeenCalled();

    view.rerender(tree({ entryLastReadAt: CURSOR, messages: MESSAGES, hasOlderMessages: true, onLoadOlderMessages }));
    await waitFor(() => expect(document.querySelector("[data-last-read-divider]")).not.toBeNull());
    expect(document.querySelector("[data-last-read-divider]")!.closest("[data-message-id]")!.getAttribute("data-message-id")).toBe("m2");
    await waitFor(() => expect(scrollToIndex).toHaveBeenCalledWith(expect.objectContaining({ index: 2, align: "start" })));
  });
});
