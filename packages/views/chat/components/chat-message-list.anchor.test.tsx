import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, render } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import type { ChatMessage } from "@multica/core/types";
import type { ReactElement } from "react";
import enChat from "../../locales/en/chat.json";
import {
  ScrollRestorationProvider,
  type ScrollRestorationAdapter,
} from "../../platform";
import { ChatMessageList } from "./chat-message-list";
import { CHAT_FIRST_ITEM_INDEX_BASE } from "./use-chat-first-item-index";

// Reading-position restore for a DM: the list saves a view anchor
// ({ itemId, offsetInItemPx, atLiveEnd }) under `chat::<sessionId>` and a
// remount (back navigation, session switch) opens on that item instead of the
// newest message. The stub surfaces the props Virtuoso is mounted with and
// lets a test drive the callbacks the real list reports through.

interface StubProps {
  initialTopMostItemIndex?: unknown;
  rangeChanged?: (range: { startIndex: number; endIndex: number }) => void;
  atBottomStateChange?: (atBottom: boolean) => void;
}
let virtuosoProps: StubProps = {};
const scrollToIndex = vi.fn();

vi.mock("react-virtuoso", () => ({
  Virtuoso: (props: {
    ref?: { current: unknown } | ((handle: unknown) => void);
    data: unknown[];
    itemContent: (i: number, item: unknown) => ReactElement;
    computeItemKey: (i: number, item: unknown) => string;
  } & StubProps) => {
    virtuosoProps = props;
    const handle = { scrollToIndex };
    if (typeof props.ref === "function") props.ref(handle);
    else if (props.ref) props.ref.current = handle;
    return (
      <div data-testid="virtuoso-rows">
        {props.data.map((item, i) => (
          <div key={props.computeItemKey(i, item)}>{props.itemContent(i, item)}</div>
        ))}
      </div>
    );
  },
}));

const TEST_RESOURCES = { en: { chat: enChat } };

function message(id: string, i: number, sessionId: string): ChatMessage {
  return {
    id,
    chat_session_id: sessionId,
    role: i % 2 ? "assistant" : "user",
    content: `body ${id}`,
    task_id: null,
    created_at: `2026-10-0${1 + (i % 5)}T10:00:00Z`,
  };
}

const IDS = ["m1", "m2", "m3", "m4", "m5", "m6"];
const messagesFor = (sessionId: string, ids = IDS) =>
  ids.map((id, i) => message(id, i, sessionId));

let store: Map<string, string>;
let writes: number;
// The route a write is filed under. A write through the unbound setViewState is
// filed under the route current when it ARRIVES (like the desktop adapter); a
// bound writer is filed under the route current when it was bound.
let route: string;
let writeRoutes: string[];
const putEntry = (at: string, key: string, value: string | undefined) => {
  writes += 1;
  writeRoutes.push(at);
  if (value === undefined) store.delete(key);
  else store.set(key, value);
};
const adapter: ScrollRestorationAdapter = {
  get: () => undefined,
  getViewState: (key) => store.get(key),
  setViewState: (key, value) => putEntry(route, key, value),
  bindViewStateWriter: () => {
    const bound = route;
    return (key, value) => putEntry(bound, key, value);
  },
};

function mount(sessionId: string, messages: ChatMessage[]) {
  const qc = new QueryClient();
  return render(
    <I18nProvider locale="en" resources={TEST_RESOURCES}>
      <QueryClientProvider client={qc}>
        <ScrollRestorationProvider adapter={adapter}>
          <ChatMessageList
            key={sessionId}
            sessionId={sessionId}
            messages={messages}
            pendingTask={null}
            availability={undefined}
          />
        </ScrollRestorationProvider>
      </QueryClientProvider>
    </I18nProvider>,
  );
}

// jsdom has no layout (every rect is 0), so a saved offset of 0 is already "landed";
// a scroll event is what tells the list to notice.
const land = (root: Element) => act(() => void root.dispatchEvent(new Event("scroll")));

const saveAnchor = (sessionId: string, anchor: object) =>
  store.set(`chat::${sessionId}`, JSON.stringify(anchor));
const savedAnchor = (sessionId: string) => {
  const raw = store.get(`chat::${sessionId}`);
  return raw === undefined ? undefined : JSON.parse(raw);
};

beforeEach(() => {
  scrollToIndex.mockClear();
  store = new Map();
  writes = 0;
  route = "/chat";
  writeRoutes = [];
  virtuosoProps = {};
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("ChatMessageList reading-position restore", () => {
  it("opens on the saved anchor item instead of the newest message", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
    const view = mount("s1", messagesFor("s1"));

    expect(virtuosoProps.initialTopMostItemIndex).toEqual({
      index: 2,
      align: "start",
      offset: 20,
    });
    // Shown straight away: there is no live end to wait for.
    const root = view.container.querySelector("[data-tab-scroll-root]");
    expect(root?.className).not.toContain("invisible");
  });

  it("starts at the newest message when the reader was at the live end", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 0, atLiveEnd: true });
    mount("s1", messagesFor("s1"));

    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: "LAST", align: "end" });
  });

  it("starts at the newest message when nothing was saved", () => {
    mount("s1", messagesFor("s1"));

    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: "LAST", align: "end" });
  });

  it("starts at the newest message when the anchor item is not loaded", () => {
    saveAnchor("s1", { itemId: "gone", offsetInItemPx: 0, atLiveEnd: false });
    mount("s1", messagesFor("s1"));

    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: "LAST", align: "end" });
  });

  it("starts at the newest message when the saved entry is malformed", () => {
    store.set("chat::s1", "not json");
    mount("s1", messagesFor("s1"));

    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: "LAST", align: "end" });
  });

  it("keeps a separate anchor per session", () => {
    saveAnchor("s1", { itemId: "m4", offsetInItemPx: 0, atLiveEnd: false });
    mount("s2", messagesFor("s2"));

    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: "LAST", align: "end" });
  });

  it("records the top visible item with its offset while the reader scrolls", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 0, atLiveEnd: false });
    const view = mount("s1", messagesFor("s1"));
    const root = view.container.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m5"]')!;
    land(root);
    root.getBoundingClientRect = () => ({ top: 100, bottom: 700 }) as DOMRect;
    row.getBoundingClientRect = () => ({ top: 80, bottom: 180 }) as DOMRect;

    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 4, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 5 }));

    expect(savedAnchor("s1")).toEqual({ itemId: "m5", offsetInItemPx: 20, atLiveEnd: false });
  });

  it("keeps the offset current while the reader scrolls inside a tall reply", () => {
    vi.useFakeTimers();
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 0, atLiveEnd: false });
    const view = mount("s1", messagesFor("s1"));
    const root = view.container.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m5"]')!;
    land(root);
    root.getBoundingClientRect = () => ({ top: 100, bottom: 700 }) as DOMRect;
    row.getBoundingClientRect = () => ({ top: 80, bottom: 1500 }) as DOMRect;
    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 4, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 5 }));
    expect(savedAnchor("s1")?.offsetInItemPx).toBe(20);

    // 700 px further down the same tall row: the range endpoints do not change,
    // so Virtuoso reports nothing; only the scroll event carries the new offset.
    row.getBoundingClientRect = () => ({ top: -620, bottom: 800 }) as DOMRect;
    act(() => {
      root.dispatchEvent(new Event("scroll"));
      vi.advanceTimersByTime(600);
    });

    expect(savedAnchor("s1")).toEqual({ itemId: "m5", offsetInItemPx: 720, atLiveEnd: false });
  });

  it("records atLiveEnd when the reader returns to the bottom", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 0, atLiveEnd: false });
    const view = mount("s1", messagesFor("s1"));
    land(view.container.querySelector("[data-tab-scroll-root]")!);

    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 4, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 5 }));
    act(() => virtuosoProps.atBottomStateChange?.(true));

    expect(savedAnchor("s1")?.atLiveEnd).toBe(true);
  });

  it("does not overwrite the saved anchor before the list has landed", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 0, atLiveEnd: false });
    store.set("chat::s2", JSON.stringify({ itemId: "m2", offsetInItemPx: 0, atLiveEnd: false }));
    // A fresh session with no anchor is still hidden, waiting for the live end:
    // the range Virtuoso reports on its way there is not the reader's position.
    mount("s3", messagesFor("s3"));

    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 0, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 1 }));

    expect(savedAnchor("s3")).toBeUndefined();
  });
});

describe("ChatMessageList restore landing (CHE-12454)", () => {
  it("does not overwrite the saved anchor with ranges reported before the restore landed", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
    mount("s1", messagesFor("s1"));
    writes = 0;

    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 0, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 1 }));
    act(() => virtuosoProps.atBottomStateChange?.(true));

    expect(writes).toBe(0);
    expect(savedAnchor("s1")).toEqual({ itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
  });

  it("scrolls the anchor row back to its saved offset when measuring moved it", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
    const view = mount("s1", messagesFor("s1"));
    const root = view.container.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m3"]')!;
    let scrollTop = 500;
    Object.defineProperty(root, "scrollTop", { configurable: true, get: () => scrollTop, set: (v) => (scrollTop = v) });
    root.getBoundingClientRect = () => ({ top: 100, bottom: 700 }) as DOMRect;
    // Row heights above it settled taller than the estimate: the row sits 130px
    // below the viewport top instead of 20px above it.
    row.getBoundingClientRect = () => ({ top: 230 - (scrollTop - 500), bottom: 900 }) as DOMRect;

    land(root);

    expect(scrollTop).toBe(650); // row top relative to viewport is now -20
    // Landed: ranges are the reader's position from here on.
    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 2, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 3 }));
    expect(savedAnchor("s1")).toEqual({ itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
  });

  it("keeps the restore target while the browser clamps the correction, then lands once the extent grows", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
    const view = mount("s1", messagesFor("s1"));
    const root = view.container.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m3"]')!;
    let scrollTop = 500;
    let maxScroll = 600; // rows below are still unmeasured: the extent is short
    Object.defineProperty(root, "scrollTop", {
      configurable: true,
      get: () => scrollTop,
      set: (v) => (scrollTop = Math.min(v, maxScroll)),
    });
    root.getBoundingClientRect = () => ({ top: 100, bottom: 700 }) as DOMRect;
    row.getBoundingClientRect = () => ({ top: 230 - (scrollTop - 500), bottom: 900 }) as DOMRect;

    land(root);
    expect(scrollTop).toBe(600); // clamped: the row is 30px below the viewport top, not at -20

    // Not landed: ranges are still not the reader's position.
    writes = 0;
    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 0, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 1 }));
    expect(writes).toBe(0);

    maxScroll = 1000; // later measurement grew the extent
    land(root);
    expect(scrollTop).toBe(650);
    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 2, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 3 }));
    expect(savedAnchor("s1")).toEqual({ itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
  });

  it("restores when the messages arrive after the first render", () => {
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 20, atLiveEnd: false });
    const view = mount("s1", []);
    expect(virtuosoProps.initialTopMostItemIndex).toEqual({ index: "LAST", align: "end" });

    view.rerender(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ScrollRestorationProvider adapter={adapter}>
            <ChatMessageList key="s1" sessionId="s1" messages={messagesFor("s1")} pendingTask={null} availability={undefined} />
          </ScrollRestorationProvider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(scrollToIndex).toHaveBeenCalledWith({ index: 2, align: "start", offset: 20 });
  });
});

describe("ChatMessageList anchor persistence under scroll (CHE-3234)", () => {
  function mountScrolling() {
    vi.useFakeTimers();
    saveAnchor("s1", { itemId: "m3", offsetInItemPx: 0, atLiveEnd: false });
    const view = mount("s1", messagesFor("s1"));
    const root = view.container.querySelector<HTMLElement>("[data-tab-scroll-root]")!;
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m5"]')!;
    land(root);
    root.getBoundingClientRect = () => ({ top: 100, bottom: 700 }) as DOMRect;
    let rowTop = 80;
    row.getBoundingClientRect = () => ({ top: rowTop, bottom: rowTop + 1400 }) as DOMRect;
    act(() => virtuosoProps.rangeChanged?.({ startIndex: CHAT_FIRST_ITEM_INDEX_BASE + 4, endIndex: CHAT_FIRST_ITEM_INDEX_BASE + 5 }));
    writes = 0;
    return { view, root, scrollTo: (top: number) => (rowTop = top) };
  }

  it("persists at most 3 times for 100 scroll events in 1 s", () => {
    const { root, scrollTo } = mountScrolling();

    act(() => {
      for (let i = 0; i < 100; i++) {
        scrollTo(80 - i * 5);
        root.dispatchEvent(new Event("scroll"));
        vi.advanceTimersByTime(10);
      }
    });

    expect(writes).toBeLessThanOrEqual(3);
  });

  it("persists the last anchor when the list unmounts mid-throttle", () => {
    const { view, root, scrollTo } = mountScrolling();

    act(() => {
      scrollTo(-900);
      root.dispatchEvent(new Event("scroll"));
      vi.advanceTimersByTime(20); // one frame: measured, not yet persisted
    });
    view.unmount();

    expect(savedAnchor("s1")).toEqual({ itemId: "m5", offsetInItemPx: 1000, atLiveEnd: false });
  });

  it("persists the pending anchor on pagehide", () => {
    const { root, scrollTo } = mountScrolling();

    act(() => {
      root.dispatchEvent(new Event("scroll"));
      vi.advanceTimersByTime(20);
      scrollTo(-400);
      root.dispatchEvent(new Event("scroll"));
      vi.advanceTimersByTime(20);
      window.dispatchEvent(new Event("pagehide"));
    });

    expect(savedAnchor("s1")?.offsetInItemPx).toBe(500);
  });

  // jsdom has no layout: the rows only measure while they are still attached,
  // as in a browser. A drain that runs after React removed the DOM reads zeros.
  function measureWhileConnected(root: HTMLElement, row: HTMLElement, rowTop: () => number) {
    row.getBoundingClientRect = () =>
      (row.isConnected ? { top: rowTop(), bottom: rowTop() + 1400 } : { top: 0, bottom: 0 }) as DOMRect;
    root.getBoundingClientRect = () => (root.isConnected ? { top: 100, bottom: 700 } : { top: 0, bottom: 0 }) as DOMRect;
  }

  it("persists the offset of a scroll whose frame has not run when the list unmounts", () => {
    const { view, root, scrollTo } = mountScrolling();
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m5"]')!;
    const top = -900;
    measureWhileConnected(root, row, () => top);
    scrollTo(top);

    act(() => {
      root.dispatchEvent(new Event("scroll")); // frame queued, never run
    });
    view.unmount();

    expect(savedAnchor("s1")).toEqual({ itemId: "m5", offsetInItemPx: 1000, atLiveEnd: false });
  });

  it("persists the offset of a scroll whose frame has not run on pagehide", () => {
    const { view, root } = mountScrolling();
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m5"]')!;
    measureWhileConnected(root, row, () => -400);

    act(() => {
      root.dispatchEvent(new Event("scroll"));
      window.dispatchEvent(new Event("pagehide")); // same tick, frame not run
    });

    expect(savedAnchor("s1")?.offsetInItemPx).toBe(500);
  });

  it("files the unmount flush under the route the list was scrolled on", () => {
    const { view, root, scrollTo } = mountScrolling();
    act(() => {
      scrollTo(-900);
      root.dispatchEvent(new Event("scroll"));
      vi.advanceTimersByTime(20);
    });
    writeRoutes = [];

    route = "/issues"; // navigation commits before the old view unmounts
    view.unmount();

    expect(writeRoutes).toEqual(["/chat"]);
  });
  it("files a frame drained at unmount under the route the scroll happened on", () => {
    const { view, root } = mountScrolling();
    const row = view.container.querySelector<HTMLElement>('[data-message-id="m5"]')!;
    measureWhileConnected(root, row, () => -900);
    writeRoutes = [];

    act(() => {
      root.dispatchEvent(new Event("scroll")); // frame queued on /chat, never run
    });
    route = "/issues"; // navigation commits before the frame or the unmount
    view.unmount();

    expect(writeRoutes).toEqual(["/chat"]);
  });
});
