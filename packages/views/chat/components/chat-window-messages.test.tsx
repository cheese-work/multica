import { act, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AnimatePresence } from "motion/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { chatKeys } from "@multica/core/chat/queries";
import { ApiError } from "@multica/core/api";
import type { ChatMessage, ChatSession } from "@multica/core/types";
import { seedChatPages } from "../../test/chat-store";
import { ChatWindowMessages } from "./chat-window-messages";

const fetchMessages = vi.hoisted(() => vi.fn());
vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: { listChatMessagesPage: fetchMessages },
}));
vi.mock("./interactive-login-banner", () => ({
  InteractiveLoginBanner: () => <div data-testid="login-banner" />,
}));
vi.mock("@multica/core/chat/mutations", () => ({
  useRegenerateChatQuickActions: () => ({ mutateAsync: vi.fn() }),
}));
const listProps = vi.hoisted(() => ({
  current: null as null | { revealKey?: string | null; onRevealed?: () => void;
    enterTransition?: string | null },
}));
vi.mock("./chat-message-list", () => ({
  ChatMessageList: ({
    active,
    messages,
    revealKey,
    onRevealed,
    continuedFromSessionId,
    enterTransition,
  }: {
    active: boolean;
    messages: ChatMessage[];
    revealKey?: string | null;
    onRevealed?: () => void;
    continuedFromSessionId?: string | null;
    enterTransition?: string | null;
  }) => {
    listProps.current = { revealKey, onRevealed, enterTransition };
    return (
      <div data-testid="messages" data-active={active} data-continued-from={continuedFromSessionId ?? ""}>
        {messages.map((message) => <p key={message.id}>{message.content}</p>)}
      </div>
    );
  },
  ChatMessageSkeleton: () => <div data-testid="skeleton" />,
}));

function message(id: string, sessionId = "session-1"): ChatMessage {
  return {
    id, chat_session_id: sessionId, role: "user", content: id,
    task_id: null, created_at: "2026-10-20T00:00:00Z",
  };
}

function renderWindow(
  open: boolean,
  opts: {
    initial?: ChatMessage[];
    session?: Partial<ChatSession>;
    interactiveLoginRequired?: boolean;
    seed?: (qc: QueryClient, key: readonly unknown[]) => void;
    onMessages?: (messages: ChatMessage[]) => void;
    sessionId?: string | null;
    cached?: boolean;
    onReady?: () => void;
  } = {},
) {
  const { cached = true, onReady } = opts;
  let sessionId = opts.sessionId === undefined ? "session-1" : opts.sessionId;
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const key = chatKeys.messagesPage("session-1");
  if (opts.seed) opts.seed(qc, key);
  else if (cached) seedChatPages(qc, "session-1", opts.initial ?? [message("initial message")]);
  const content = (isOpen: boolean) => (
    <QueryClientProvider client={qc}>
      <AnimatePresence initial={false}>
        {isOpen && (
          <ChatWindowMessages
            sessionId={sessionId}
            session={opts.session as ChatSession | undefined}
            interactiveLoginRequired={opts.interactiveLoginRequired ?? false}
            onMessages={opts.onMessages}
            pendingTask={undefined}
            pendingTaskLoading={false}
            availability={undefined}
            onQuickAction={vi.fn()}
            quickActionsDisabled={false}
            quickActionsPendingMessageId={null}
            onReady={onReady}
          >
            <div>empty</div>
          </ChatWindowMessages>
        )}
      </AnimatePresence>
    </QueryClientProvider>
  );
  const view = render(content(open));
  return {
    qc,
    key,
    setOpen: (isOpen: boolean) => view.rerender(content(isOpen)),
    setSessionId: (next: string | null) => {
      sessionId = next;
      view.rerender(content(open));
    },
    observers: () => qc.getQueryCache().find({ queryKey: key })?.getObserversCount() ?? 0,
  };
}

beforeEach(() => {
  fetchMessages.mockReset();
  listProps.current = null;
});

// MUL-8417: the window fades in around this area, so it must say when the area
// has something to show rather than an empty, hidden list.
describe("floating chat message readiness", () => {
  it("is ready at once for the empty state of a new chat", () => {
    const onReady = vi.fn();
    renderWindow(true, { sessionId: null, onReady });
    expect(screen.getByText("empty")).toBeInTheDocument();
    expect(onReady).toHaveBeenCalled();
  });

  it("is ready at once for the skeleton of an uncached session", () => {
    fetchMessages.mockReturnValue(new Promise(() => {}));
    const onReady = vi.fn();
    renderWindow(true, { cached: false, onReady });
    expect(screen.getByTestId("skeleton")).toBeInTheDocument();
    expect(onReady).toHaveBeenCalled();
  });

  it("leaves a list's readiness to the list, named by its session", () => {
    const onReady = vi.fn();
    renderWindow(true, { onReady });
    expect(screen.getByTestId("messages")).toBeInTheDocument();
    expect(onReady).not.toHaveBeenCalled();
    expect(listProps.current?.revealKey).toBe("session-1");
    expect(listProps.current?.onRevealed).toBe(onReady);
  });

  it("does not report ready while the area is leaving", () => {
    const onReady = vi.fn();
    const { setOpen } = renderWindow(true, { sessionId: null, onReady });
    onReady.mockClear();
    setOpen(false);
    expect(onReady).not.toHaveBeenCalled();
  });
});

describe("floating chat message containment (CHE-12453)", () => {
  it("lets the message area shrink below wide content", () => {
    renderWindow(true);
    expect(screen.getByTestId("messages").parentElement!.className).toContain("min-w-0");
  });
});

describe("floating chat message lifetime", () => {
  it("keeps message observers absent when the window starts closed", () => {
    const { observers } = renderWindow(false);
    expect(screen.queryByTestId("messages")).not.toBeInTheDocument();
    expect(observers()).toBe(0);
    expect(fetchMessages).not.toHaveBeenCalled();
  });

  it("follows immediately on open, stops during exit, then reads new data on reopen", async () => {
    const { qc, setOpen, observers } = renderWindow(true);
    expect(screen.getByTestId("messages")).toHaveAttribute("data-active", "true");
    expect(observers()).toBe(1);

    setOpen(false);
    expect(screen.getByTestId("messages")).toHaveAttribute("data-active", "false");
    // The observer leaves in the unmount's passive cleanup, which can trail the DOM removal.
    await waitFor(() => {
      expect(screen.queryByTestId("messages")).not.toBeInTheDocument();
      expect(observers()).toBe(0);
    });

    act(() => seedChatPages(qc, "session-1", [message("arrived while closed")]));
    setOpen(true);
    expect(screen.getByText("arrived while closed")).toBeInTheDocument();
    expect(screen.getByTestId("messages")).toHaveAttribute("data-active", "true");
    expect(observers()).toBe(1);
  });

  it("cancels an interrupted exit without losing the live list", async () => {
    const { setOpen, observers } = renderWindow(true);
    const list = screen.getByTestId("messages");
    setOpen(false);
    setOpen(true);
    expect(screen.getByTestId("messages")).toBe(list);
    expect(list).toHaveAttribute("data-active", "true");
    await waitFor(() => expect(list.parentElement?.style.opacity).toBe("1"));
    expect(observers()).toBe(1);
  });

  it("fetches the full message window when its inactive cache was collected", async () => {
    const { qc, key, setOpen, observers } = renderWindow(true);
    setOpen(false);
    await waitFor(() => expect(screen.queryByTestId("messages")).not.toBeInTheDocument());
    await waitFor(() => expect(observers()).toBe(0));
    qc.removeQueries({ queryKey: key });
    fetchMessages.mockResolvedValue({ messages: [message("refetched after collection")], limit: 50, has_more: false });

    setOpen(true);

    expect(await screen.findByText("refetched after collection")).toBeInTheDocument();
    expect(fetchMessages).toHaveBeenCalledTimes(1);
  });
});

describe("fork session links and interactive login", () => {
  it("shows the list for an empty session that continues another one", () => {
    renderWindow(true, { initial: [], session: { continued_from_session_id: "older" } });
    expect(screen.getByTestId("messages")).toHaveAttribute("data-continued-from", "older");
    expect(screen.queryByText("empty")).not.toBeInTheDocument();
  });

  it("shows the empty state for an empty session with no links", () => {
    renderWindow(true, { initial: [] });
    expect(screen.getByText("empty")).toBeInTheDocument();
  });

  it("shows the login banner instead of the list when sessions need an interactive login", () => {
    renderWindow(true, { interactiveLoginRequired: true });
    expect(screen.getByTestId("login-banner")).toBeInTheDocument();
    expect(screen.queryByTestId("messages")).not.toBeInTheDocument();
  });

  it("shows the login banner when the message page itself needs an interactive login", async () => {
    fetchMessages.mockRejectedValue(
      new ApiError("login", 403, "Forbidden", { code: "interactive_login_required" }),
    );
    renderWindow(true, { seed: () => {} });
    expect(await screen.findByTestId("login-banner")).toBeInTheDocument();
    expect(screen.queryByText("empty")).not.toBeInTheDocument();
  });
});

// The window's annotation hook needs the message ids, but the observer that
// reads them must leave with the fading list (the floating-chat lifetime), so
// the list reports them upward instead of the window subscribing itself.
describe("message report for annotations", () => {
  it("reports the loaded messages while mounted and an empty list once it leaves", async () => {
    const seen: string[][] = [];
    const { setOpen } = renderWindow(true, {
      initial: [{ ...message("a1"), role: "assistant" }],
      onMessages: (messages) => seen.push(messages.map((m) => m.id)),
    });
    await waitFor(() => expect(seen.at(-1)).toEqual(["a1"]));

    setOpen(false);
    await waitFor(() => expect(screen.queryByTestId("messages")).not.toBeInTheDocument());
    await waitFor(() => expect(seen.at(-1)).toEqual([]));
  });
});

describe("floating chat session reveal", () => {
  it.each([null, "session-1"])("does not fade a new chat's first history after %s", (initialSession) => {
    fetchMessages.mockReturnValue(new Promise(() => {}));
    const view = renderWindow(true, { sessionId: initialSession });
    if (initialSession !== null) view.setSessionId(null);
    seedChatPages(view.qc, "session-2", [message("target", "session-2")]);
    view.setSessionId("session-2");
    expect(listProps.current?.revealKey).toBe("session-2");
    expect(listProps.current?.enterTransition).toBeNull();
  });

  it("fades a cached target without animating initial history", () => {
    fetchMessages.mockReturnValue(new Promise(() => {}));
    const view = renderWindow(true);
    expect(listProps.current?.enterTransition).toBeNull();
    seedChatPages(view.qc, "session-2", [message("target", "session-2")]);
    view.setSessionId("session-2");
    expect(listProps.current?.revealKey).toBe("session-2");
    expect(listProps.current?.enterTransition).toBe("fade");
  });

  it("retains the fade until an uncached target becomes visible", async () => {
    let finish!: (value: { messages: ChatMessage[]; limit: number; has_more: boolean }) => void;
    fetchMessages.mockReturnValue(new Promise((resolve) => { finish = resolve; }));
    const view = renderWindow(true);
    view.setSessionId("session-2");
    expect(screen.getByTestId("skeleton")).toBeInTheDocument();
    await act(async () => {
      finish({ messages: [message("target", "session-2")], limit: 50, has_more: false });
    });
    await waitFor(() => expect(listProps.current?.revealKey).toBe("session-2"));
    expect(listProps.current?.enterTransition).toBe("fade");
  });
});
