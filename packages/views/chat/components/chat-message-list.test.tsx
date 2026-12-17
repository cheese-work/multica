import { describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import { WorkspaceSlugProvider } from "@multica/core/paths";
import { NavigationProvider } from "../../navigation";
import { chatKeys } from "@multica/core/chat/queries";
import { TooltipProvider } from "@multica/ui/components/ui/tooltip";
import { seedChatPages } from "../../test/chat-store";
import type { Attachment, ChatMessage, ChatQuickAction, ChatSession, TaskMessagePayload } from "@multica/core/types";
import type { ComponentProps, ReactElement } from "react";
import enChat from "../../locales/en/chat.json";
import zhHansAgents from "../../locales/zh-Hans/agents.json";
import zhHansChat from "../../locales/zh-Hans/chat.json";

// The live timeline is a real list row rather than Virtuoso chrome (MUL-4922),
// so it shares one identity with the persisted assistant row and keeps its
// Mermaid/HTML blocks mounted across task completion. Real react-virtuoso
// renders its Footer but NO data rows under jsdom's zero-height viewport, so
// these tests must stub it to see rows at all. computeItemKey is still applied
// here — it is what expresses the live -> persisted identity.
vi.mock("react-virtuoso", () => ({
  Virtuoso: ({
    data,
    itemContent,
    computeItemKey,
    components,
    context,
    followOutput,
    initialTopMostItemIndex,
  }: {
    data: unknown[];
    itemContent: (i: number, item: unknown) => ReactElement;
    computeItemKey: (i: number, item: unknown) => string;
    components?: { Header?: (p: { context?: unknown }) => ReactElement | null; Footer?: (p: { context?: unknown }) => ReactElement | null };
    context?: unknown;
    followOutput?: (atBottom: boolean) => "smooth" | "auto" | false;
    initialTopMostItemIndex?: unknown;
  }) => {
    const Header = components?.Header;
    const Footer = components?.Footer;
    return (
      <div
        data-follow-at-bottom={String(followOutput?.(true))}
        data-follow-away-from-bottom={String(followOutput?.(false))}
        data-initial-position={JSON.stringify(initialTopMostItemIndex)}
      >
        {Header ? <Header context={context} /> : null}
        {data.map((item, i) => (
          <div key={computeItemKey(i, item)} data-row-key={computeItemKey(i, item)}>
            {itemContent(i, item)}
          </div>
        ))}
        {Footer ? <Footer context={context} /> : null}
      </div>
    );
  },
}));

vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => <span data-testid="agent-avatar" /> }));
vi.mock("@multica/core/workspace/hooks", () => ({ useActorName: () => ({ getActorName: () => "Terra" }) }));

import { ChatMessageList } from "./chat-message-list";

const TEST_RESOURCES = { en: { chat: enChat } };
const TASK_ID = "6af44cbe-80ab-4dfe-b07d-bd3cfd588f4d";

describe("ChatMessageList continuation announcements", () => {
  const previousSessionId = "22222222-2222-4222-8222-222222222222";
  const nextSessionId = "33333333-3333-4333-8333-333333333333";
  const summary = {
    id: "summary", chat_session_id: nextSessionId, role: "assistant" as const,
    content: "Retained context without a previous DM link. ".repeat(200),
    message_kind: "continuation_summary" as const, task_id: null, created_at: "2026-10-13T00:00:00Z",
  };

  function renderContinuation(links: { continuedFromSessionId?: string; continuedIntoSessionId?: string } = {}, messages: ChatMessage[] = [summary]) {
    return render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <WorkspaceSlugProvider slug="acme">
          <NavigationProvider value={{ push: vi.fn(), replace: vi.fn(), back: vi.fn(), pathname: "/acme/chat", searchParams: new URLSearchParams(), hash: "", getShareableUrl: (path) => path }}>
            <QueryClientProvider client={new QueryClient()}>
              <ChatMessageList messages={messages} pendingTask={null} availability="online" {...links} />
            </QueryClientProvider>
          </NavigationProvider>
        </WorkspaceSlugProvider>
      </I18nProvider>,
    );
  }

  it("puts the metadata-driven source announcement and a collapsed summary in one block and opens at the newest item", () => {
    const { container } = renderContinuation({ continuedFromSessionId: previousSessionId });
    const link = screen.getByRole("link", { name: "previous DM" });
    expect(link).toHaveAttribute("href", `/acme/chat?session=${previousSessionId}`);
    expect(link.parentElement).toHaveClass("text-muted-foreground");
    expect(link.parentElement).toHaveTextContent("Continued from previous DM");
    const disclosure = screen.getByRole("button", { name: "Show earlier context" });
    expect(screen.queryByRole("button", { name: "Conversation summary" })).not.toBeInTheDocument();
    expect(disclosure).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText(/Retained context/)).not.toBeInTheDocument();
    expect(container.querySelector("[data-initial-position]")).toHaveAttribute("data-initial-position", JSON.stringify({ index: "LAST", align: "end" }));
    fireEvent.click(disclosure);
    expect(disclosure).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText(/Retained context/)).toBeInTheDocument();
  });

  it("shows the archived source's successor link at the end of its transcript", () => {
    renderContinuation({ continuedIntoSessionId: nextSessionId });
    const link = screen.getByRole("link", { name: "Continued in →" });
    expect(link).toHaveAttribute("href", `/acme/chat?session=${nextSessionId}`);
    expect(link.parentElement).toHaveClass("text-muted-foreground");
    expect(screen.getByRole("button", { name: "Show earlier context" }).compareDocumentPosition(link) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("keeps legacy summaries readable without inventing a continuation link", () => {
    renderContinuation();
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
    expect(screen.getByText("Conversation summary")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Show earlier context" }));
    expect(screen.getByText(/Retained context/)).toBeInTheDocument();
  });

  it("links forward even when the archived source had no messages", () => {
    renderContinuation({ continuedIntoSessionId: nextSessionId }, []);
    expect(screen.getByRole("link", { name: "Continued in →" })).toHaveAttribute("href", `/acme/chat?session=${nextSessionId}`);
  });
});

describe("ChatMessageList predecessor DMs", () => {
  const [first, second, third] = [
    "11111111-1111-4111-8111-111111111111",
    "22222222-2222-4222-8222-222222222222",
    "33333333-3333-4333-8333-333333333333",
  ] as const;
  const session = (id: string, overrides: Partial<ChatSession> = {}): ChatSession => ({
    id, workspace_id: "ws", agent_id: "agent", creator_id: "u", title: `DM ${id.slice(0, 1)}`,
    status: "archived", has_unread: false, created_at: "2026-10-13T00:00:00Z",
    updated_at: "2026-10-13T00:00:00Z", ...overrides,
  });
  const chain = [
    session(first, { continued_into_session_id: second }),
    session(second, { continued_from_session_id: first, continued_into_session_id: third }),
    session(third, { status: "active", continued_from_session_id: second }),
  ];
  const message = (sessionId: string, id: string, role: "user" | "assistant", content: string): ChatMessage => ({
    id, chat_session_id: sessionId, role, content, task_id: null, created_at: "2026-10-12T00:00:00Z",
  });
  const summary: ChatMessage = {
    id: "sum", chat_session_id: third, role: "assistant", content: "Summary of the past",
    message_kind: "continuation_summary", task_id: null, created_at: "2026-10-13T00:00:00Z",
  };

  const expandContext = () => fireEvent.click(screen.getByRole("button", { name: "Show earlier context" }));

  function renderChain({ onQuoteMessage, sessions = chain }: { onQuoteMessage?: (content: string) => void; sessions?: ChatSession[] | null } = {}) {
    const qc = new QueryClient();
    const seed = (id: string, messages: ChatMessage[]) =>
      seedChatPages(qc, id, messages);
    seed(first, [message(first, "a1", "user", "Oldest question"), message(first, "a2", "assistant", "Oldest answer")]);
    seed(second, [message(second, "b1", "user", "Middle question"), message(second, "b2", "assistant", "Middle **answer**\nsecond line")]);
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <WorkspaceSlugProvider slug="acme">
          <NavigationProvider value={{ push: vi.fn(), replace: vi.fn(), back: vi.fn(), pathname: "/acme/chat", searchParams: new URLSearchParams(), hash: "", getShareableUrl: (path) => path }}>
            <QueryClientProvider client={qc}>
              <ChatMessageList
                messages={[summary]} pendingTask={null} availability="online" sessionId={third}
                continuedFromSessionId={second} sessions={sessions ?? undefined} onQuoteMessage={onQuoteMessage}
              />
            </QueryClientProvider>
          </NavigationProvider>
        </WorkspaceSlugProvider>
      </I18nProvider>,
    );
  }

  it("shows one collapsed section per earlier DM of a 3-DM chain, oldest first", () => {
    renderChain();
    expandContext();
    const sections = screen.getAllByRole("button", { name: /^Earlier DM/ });
    expect(sections.map((b) => b.textContent)).toEqual(["Earlier DM · DM 1", "Earlier DM · DM 2"]);
    for (const section of sections) expect(section).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("Oldest question")).not.toBeInTheDocument();
    expect(screen.queryByText("Middle question")).not.toBeInTheDocument();
    // Above the new DM's own messages.
    // The summary shares the one expand with them.
    expect(screen.getByText("Summary of the past")).toBeInTheDocument();
  });

  it("expands a section to its messages, read-only", () => {
    renderChain();
    expandContext();
    fireEvent.click(screen.getByRole("button", { name: "Earlier DM · DM 1" }));
    expect(screen.getByText("Oldest question")).toBeInTheDocument();
    expect(screen.getByText("Oldest answer")).toBeInTheDocument();
    expect(screen.queryByText("Middle question")).not.toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
  });

  it("quotes the exact text of a predecessor message", () => {
    const onQuoteMessage = vi.fn();
    renderChain({ onQuoteMessage });
    expandContext();
    fireEvent.click(screen.getByRole("button", { name: "Earlier DM · DM 2" }));
    const quotes = screen.getAllByRole("button", { name: "Quote" });
    expect(quotes).toHaveLength(2);
    fireEvent.click(quotes[1]!);
    expect(onQuoteMessage).toHaveBeenCalledExactlyOnceWith("Middle **answer**\nsecond line");
  });

  it("offers no quote action when the host cannot take one", () => {
    renderChain();
    expandContext();
    fireEvent.click(screen.getByRole("button", { name: "Earlier DM · DM 2" }));
    expect(screen.getByText("Middle question")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Quote" })).not.toBeInTheDocument();
  });

  it("falls back to the single previous-DM link while the session list is unknown", () => {
    renderChain({ sessions: null });
    expect(screen.queryByRole("button", { name: /^Earlier DM/ })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "previous DM" })).toHaveAttribute("href", `/acme/chat?session=${second}`);
  });

  it("stops at a chain loop instead of repeating sections", () => {
    const loop = [
      session(first, { continued_from_session_id: second }),
      session(second, { continued_from_session_id: first }),
      session(third, { status: "active", continued_from_session_id: second }),
    ];
    renderChain({ sessions: loop });
    expandContext();
    expect(screen.getAllByRole("button", { name: /^Earlier DM/ })).toHaveLength(2);
  });
});

describe("ChatMessageList fork links", () => {
  const sourceId = "44444444-4444-4444-8444-444444444444";
  const childId = "55555555-5555-4555-8555-555555555555";
  const otherChildId = "66666666-6666-4666-8666-666666666666";
  const message = (id: string, role: "user" | "assistant", content: string): ChatMessage => ({
    id, chat_session_id: childId, role, content, task_id: null, created_at: "2026-10-13T00:00:00Z",
  });
  const copiedUser = message("m1", "user", "Copied question");
  const copiedReply = message("m2", "assistant", "Copied answer");
  const newUser = message("m3", "user", "First new message");
  const copied = [copiedUser, copiedReply];
  const session = (overrides: Partial<ChatSession>): ChatSession => ({
    id: sourceId, workspace_id: "ws", agent_id: "agent", creator_id: "u", title: "",
    status: "active", has_unread: false, created_at: "2026-10-13T00:00:00Z",
    updated_at: "2026-10-13T00:00:00Z", ...overrides,
  });
  const forkProps = {
    sessionId: childId,
    forkedFromSessionId: sourceId,
    forkLastMessageId: "m2",
    forkMessageCount: 2,
    sessions: [session({ title: "Launch plan" })],
  };

  function renderFork(props: Partial<ComponentProps<typeof ChatMessageList>>, messages: ChatMessage[] = copied) {
    return render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <WorkspaceSlugProvider slug="acme">
          <NavigationProvider value={{ push: vi.fn(), replace: vi.fn(), back: vi.fn(), pathname: "/acme/chat", searchParams: new URLSearchParams(), hash: "", getShareableUrl: (path) => path }}>
            <QueryClientProvider client={new QueryClient()}>
              <ChatMessageList messages={messages} pendingTask={null} availability="online" {...props} />
            </QueryClientProvider>
          </NavigationProvider>
        </WorkspaceSlugProvider>
      </I18nProvider>,
    );
  }

  it("draws one dimmed divider inside the last copied message's row, below it", () => {
    const { container } = renderFork(forkProps, [...copied, newUser]);
    const separators = screen.getAllByRole("separator");
    expect(separators).toHaveLength(1);
    const divider = separators[0]!;
    const row = divider.closest("[data-row-key]")!;
    expect(row).toHaveTextContent("Copied answer");
    expect(row).not.toHaveTextContent("Copied question");
    expect(row).not.toHaveTextContent("First new message");
    expect(row.querySelectorAll("[role=separator]")).toHaveLength(1);
    expect(container.querySelectorAll("[data-row-key]")).toHaveLength(3);
    expect(screen.getByText("Copied answer").compareDocumentPosition(divider) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(divider.parentElement).toHaveClass("text-muted-foreground");
    expect(divider).toHaveAccessibleName("Forked from Launch plan · 2 messages copied");
  });

  it("links the titled source in the app and states how many messages were copied", () => {
    renderFork(forkProps);
    const link = screen.getByRole("link", { name: "Launch plan" });
    expect(link).toHaveAttribute("href", `/acme/chat?session=${sourceId}`);
    // A separator's children are presentational to assistive tech, so the
    // link must sit beside the separator, not inside it.
    expect(screen.getByRole("separator")).not.toContainElement(link);
    expect(screen.getByRole("separator").parentElement).toHaveTextContent("Forked from Launch plan · 2 messages copied");
  });

  it("falls back to 'original DM' for an untitled source", () => {
    renderFork({ ...forkProps, sessions: [session({ title: "  " })] });
    expect(screen.getByRole("link", { name: "original DM" })).toHaveAttribute("href", `/acme/chat?session=${sourceId}`);
  });

  it("shows plain text, no link, when the source is not in the loaded list", () => {
    renderFork({ ...forkProps, sessions: [session({ id: otherChildId })] });
    expect(screen.getByRole("separator").parentElement).toHaveTextContent("Forked from a deleted DM · 2 messages copied");
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
  });

  it("does not call the source deleted while the session list is still loading", () => {
    renderFork({ ...forkProps, sessions: undefined });
    expect(screen.queryByText(/deleted DM/)).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "original DM" })).toBeInTheDocument();
  });

  it.each([
    [1, "Forked from Launch plan · 1 message copied"],
    [2, "Forked from Launch plan · 2 messages copied"],
    [120, "Forked from Launch plan · 120 messages copied"],
    [null, "Forked from Launch plan"],
  ])("words a copied count of %s", (count, text) => {
    renderFork({ ...forkProps, forkMessageCount: count });
    expect(screen.getByRole("separator").parentElement).toHaveTextContent(new RegExp(`^${text}$`));
  });

  it("draws no divider until the fork point row is loaded", () => {
    renderFork({ ...forkProps, forkLastMessageId: "m-older", hasOlderMessages: true });
    expect(screen.queryByRole("separator")).not.toBeInTheDocument();
    expect(screen.queryByText(/Forked from/)).not.toBeInTheDocument();
  });

  it("draws no divider on a session that was not forked", () => {
    renderFork({ sessionId: childId });
    expect(screen.queryByRole("separator")).not.toBeInTheDocument();
    expect(screen.queryByText("Send a message to start this branch.")).not.toBeInTheDocument();
  });

  it("shows the start-branch hint until a user message follows the fork point", () => {
    const { unmount } = renderFork(forkProps);
    const hint = screen.getByText("Send a message to start this branch.");
    expect(hint).toHaveClass("text-muted-foreground");
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    unmount();
    renderFork(forkProps, [...copied, newUser]);
    expect(screen.queryByText("Send a message to start this branch.")).not.toBeInTheDocument();
  });

  it("ignores copied user messages and a reply that follows the fork point", () => {
    renderFork(forkProps, [...copied, message("m4", "assistant", "Late reply")]);
    expect(screen.getByText("Send a message to start this branch.")).toBeInTheDocument();
  });

  it("lists no fork links on a source without children", () => {
    renderFork({ sessionId: sourceId, sessions: [session({ title: "Launch plan" })] });
    expect(screen.queryByText(/Forked into/)).not.toBeInTheDocument();
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
  });

  it("links a source to its one child and never says 'Continued in'", () => {
    renderFork({
      sessionId: sourceId,
      sessions: [session({}), session({ id: childId, title: "Branch A", forked_from_session_id: sourceId })],
    });
    const link = screen.getByRole("link", { name: "Branch A" });
    expect(link).toHaveAttribute("href", `/acme/chat?session=${childId}`);
    expect(link.parentElement).toHaveClass("text-muted-foreground");
    expect(link.parentElement).toHaveTextContent("Forked into Branch A");
    expect(screen.queryByText(/Continued in/)).not.toBeInTheDocument();
  });

  it("lists children oldest first with a 'new DM' fallback and ignores other sources' children", () => {
    renderFork({
      sessionId: sourceId,
      sessions: [
        session({}),
        session({ id: otherChildId, title: "", forked_from_session_id: sourceId, created_at: "2026-10-13T02:00:00Z" }),
        session({ id: childId, title: "Branch A", forked_from_session_id: sourceId, created_at: "2026-10-13T01:00:00Z" }),
        session({ id: "77777777-7777-4777-8777-777777777777", title: "Elsewhere", forked_from_session_id: otherChildId }),
      ],
    });
    expect(screen.getAllByRole("link").map((link) => link.textContent)).toEqual(["Branch A", "new DM"]);
  });

  describe("fork-point rows", () => {
    const m = (n: number, createdAt: string) => ({
      ...message(`m${n}`, n % 2 ? "user" : "assistant", `Message ${n}`), created_at: createdAt,
    });
    const five = [1, 2, 3, 4, 5].map((n) => m(n, `2026-10-13T00:0${n}:00Z`));
    const child = (id: string, title: string, extra: Partial<ChatSession>) =>
      session({ id, title, forked_from_session_id: sourceId, ...extra });
    const rowOf = (text: string) => screen.getByText(text).closest("[data-row-key]") as HTMLElement;
    const fork = (overrides: Partial<ChatSession>[]) =>
      renderFork({
        sessionId: sourceId,
        sessions: [session({}), ...overrides.map((o, i) => child(`child-${i}`, `Branch ${i}`, o))],
      }, five);

    it("renders 'Forked into' under the fork-point message, not at the end", () => {
      fork([{ fork_source_message_id: "m2", created_at: "2026-10-13T01:00:00Z" }]);
      const link = screen.getByRole("link", { name: "Branch 0" });
      expect(rowOf("Message 2")).toContainElement(link);
      expect(rowOf("Message 5")).not.toContainElement(link);
      const order = (a: Node, b: Node) => a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING;
      expect(order(link, screen.getByText("Message 3"))).toBeTruthy();
    });

    it("stacks several forks from one message oldest first", () => {
      fork([
        { fork_source_message_id: "m2", created_at: "2026-10-13T02:00:00Z" },
        { fork_source_message_id: "m2", created_at: "2026-10-13T01:00:00Z" },
        { fork_source_message_id: "m4", created_at: "2026-10-13T03:00:00Z" },
      ]);
      expect(within(rowOf("Message 2")).getAllByRole("link").map((l) => l.textContent)).toEqual(["Branch 1", "Branch 0"]);
      expect(within(rowOf("Message 4")).getAllByRole("link").map((l) => l.textContent)).toEqual(["Branch 2"]);
    });

    it("falls back to created_at when the fork point is not loaded, never the footer", () => {
      fork([{ fork_source_message_id: "m-older", created_at: "2026-10-13T00:03:30Z" }]);
      const link = screen.getByRole("link", { name: "Branch 0" });
      expect(rowOf("Message 3")).toContainElement(link);
    });

    it("puts a fork older than the whole loaded page before the first message", () => {
      fork([{ fork_source_message_id: "m-older", created_at: "2026-10-13T00:00:30Z" }]);
      const link = screen.getByRole("link", { name: "Branch 0" });
      expect(rowOf("Message 1")).toContainElement(link);
      expect(link.compareDocumentPosition(screen.getByText("Message 1")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    });

    it("anchors on the copied source message, not the child's own copy, past a late-visible queued row", () => {
      // m3 was queued when the fork copied m1..m2, so it is not copied and
      // surfaces later with a time before the fork's creation.
      const withQueued = [m(1, "2026-10-13T00:01:00Z"), m(2, "2026-10-13T00:02:00Z"), m(3, "2026-10-13T00:02:30Z")];
      renderFork({
        sessionId: sourceId,
        sessions: [session({}), child("child-0", "Branch 0", {
          fork_source_message_id: "m2", fork_last_message_id: "child-copy-of-m2", created_at: "2026-10-13T00:03:00Z",
        })],
      }, withQueued);
      const link = screen.getByRole("link", { name: "Branch 0" });
      expect(rowOf("Message 2")).toContainElement(link);
      expect(link.compareDocumentPosition(screen.getByText("Message 3")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    });

    it("keeps 'Continued in' in the footer", () => {
      renderFork({ sessionId: sourceId, continuedIntoSessionId: childId, sessions: [session({})] }, five);
      expect(screen.getByRole("link", { name: /Continued in/ }).closest("[data-row-key]")).toBeNull();
    });
  });
});

function taskMsg(
  seq: number,
  type: TaskMessagePayload["type"],
  extra: Partial<TaskMessagePayload> = {},
): TaskMessagePayload {
  return { task_id: TASK_ID, seq, type, ...extra } as TaskMessagePayload;
}

function pdfAttachment(id: string): Attachment {
  return {
    id,
    workspace_id: "workspace-1",
    issue_id: null,
    comment_id: null,
    chat_session_id: "session-1",
    chat_message_id: null,
    uploader_type: "member",
    uploader_id: "member-1",
    filename: "report.pdf",
    url: "/uploads/report.pdf",
    download_url: `/api/attachments/${id}/download`,
    markdown_url: `/api/attachments/${id}/download`,
    content_type: "application/pdf",
    size_bytes: 1024,
    created_at: "2026-09-17T00:00:00Z",
  };
}

// A streaming timeline whose middle (tool steps) is non-empty, so the live
// footer renders the "N steps" outer fold.
const INITIAL_MESSAGES: TaskMessagePayload[] = [
  taskMsg(0, "text", { content: "Looking into it. " }),
  taskMsg(1, "tool_use", { tool: "Bash", input: { command: "go test ./..." } }),
  taskMsg(2, "tool_result", { tool: "Bash", output: "ok" }),
];

function renderList(qc: QueryClient) {
  qc.setQueryData(chatKeys.taskMessages(TASK_ID), INITIAL_MESSAGES);
  return render(
    <I18nProvider locale="en" resources={TEST_RESOURCES}>
      <QueryClientProvider client={qc}>
        <ChatMessageList
          messages={[]}
          pendingTask={{ task_id: TASK_ID, status: "running" }}
          availability={undefined}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );
}

function sessionView(qc: QueryClient) {
  return function view(
    messages: Parameters<typeof ChatMessageList>[0]["messages"],
    pendingTask: Parameters<typeof ChatMessageList>[0]["pendingTask"],
  ) {
    return (
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList messages={messages} pendingTask={pendingTask} availability="online" />
        </QueryClientProvider>
      </I18nProvider>
    );
  };
}

function pushTaskMessage(qc: QueryClient, msg: TaskMessagePayload) {
  // Mirrors useRealtimeSync's task:message handler: a new array lands in the
  // shared task-messages cache on every streamed message.
  act(() => {
    qc.setQueryData<TaskMessagePayload[]>(
      chatKeys.taskMessages(TASK_ID),
      (old = []) => [...old, msg],
    );
  });
}

describe("ChatMessageList live follow (#6697)", () => {
  it("follows appended output immediately only while Virtuoso is at the live end", () => {
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[]}
            pendingTask={null}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    const list = container.querySelector("[data-follow-at-bottom]");
    expect(list).toHaveAttribute("data-follow-at-bottom", "auto");
    expect(list).toHaveAttribute("data-follow-away-from-bottom", "false");
  });

  it("does not follow while older history is being prepended", () => {
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[]}
            pendingTask={null}
            availability="online"
            isFetchingOlderMessages
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(container.querySelector("[data-follow-at-bottom]")).toHaveAttribute(
      "data-follow-at-bottom",
      "false",
    );
  });
});

describe("ChatMessageList live timeline (MUL-3960 regression)", () => {
  // The live footer is passed to Virtuoso through `components`. If that prop
  // is rebuilt inline on render, every streamed task:message unmounts and
  // remounts the whole footer subtree — re-parsing all Markdown and rebuilding
  // thousands of DOM rows, which froze the renderer during long agent runs.
  it("does not remount the live timeline when a streamed message arrives", async () => {
    const qc = new QueryClient();
    renderList(qc);

    const foldTrigger = await screen.findByText("2 steps");
    const footerBefore = foldTrigger.closest("div");

    pushTaskMessage(
      qc,
      taskMsg(3, "tool_use", { tool: "Read", input: { file_path: "/tmp/x" } }),
    );

    // The fold re-renders in place: same DOM node, updated count.
    const updatedTrigger = await screen.findByText("3 steps");
    expect(updatedTrigger.closest("div")).toBe(footerBefore);
    expect(document.contains(foldTrigger)).toBe(true);
  });

  it("keeps a manually expanded streaming fold open across messages and collapses it on settle", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), INITIAL_MESSAGES);
    const view = sessionView(qc);
    const { rerender } = render(view([], { task_id: TASK_ID, status: "running" }));

    const foldTrigger = await screen.findByText("2 steps");
    expect(foldTrigger.closest("button")).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("Bash result: ok")).not.toBeInTheDocument();
    act(() => {
      foldTrigger.click();
    });
    expect(screen.getByText("Bash result: ok")).toBeInTheDocument();

    pushTaskMessage(
      qc,
      taskMsg(3, "tool_use", { tool: "Read", input: { file_path: "/tmp/x" } }),
    );

    // A streamed message must not reset the user's expanded state.
    const updatedTrigger = await screen.findByText("3 steps");
    expect(updatedTrigger.closest("button")).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText("Bash result: ok")).toBeInTheDocument();

    // Settling collapses the fold again.
    rerender(view([{
      id: "persisted-answer",
      chat_session_id: "session-1",
      role: "assistant",
      content: "Done.",
      task_id: TASK_ID,
      created_at: "2026-09-17T00:00:00Z",
    }], null));
    const settledTrigger = await screen.findByText("3 steps");
    expect(settledTrigger.closest("button")).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("Bash result: ok")).not.toBeInTheDocument();
  });

  it("keeps the tool summary in the fold header after an unnamed empty result", async () => {
    const qc = new QueryClient();
    renderList(qc);
    pushTaskMessage(qc, taskMsg(3, "tool_use", {
      tool: "exec_command",
      input: { command: "git diff --quiet" },
    }));
    pushTaskMessage(qc, taskMsg(4, "tool_result", { output: "" }));

    const fold = (await screen.findByText("4 steps")).closest("button");
    expect(fold).toHaveAttribute("aria-expanded", "false");
    expect(fold).toHaveTextContent(/exec_command.*git diff --quiet/);
    expect(fold).not.toHaveTextContent("Result");
  });

  it("lifts only the latest narration below the fold while a tool runs", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", { tool: "Read", input: { path: "/tmp/x" } }),
      taskMsg(1, "text", { content: "Let me check the workspace configuration first." }),
      taskMsg(2, "tool_use", { tool: "Bash", input: { command: "pnpm run build" } }),
      taskMsg(3, "text", { content: "Please approve the sample request, then I can continue." }),
      taskMsg(4, "tool_use", { tool: "Bash", input: { command: "pnpm run synthetic-check" } }),
    ]);
    render(sessionView(qc)([], { task_id: TASK_ID, status: "running" }));

    // One collapsed fold with the running step in its header; latest narration below.
    const fold = (await screen.findByText("4 steps")).closest("button")!;
    expect(fold).toHaveAttribute("aria-expanded", "false");
    expect(fold).toHaveTextContent(/Bash.*pnpm run synthetic-check/);
    const narration = screen.getByText("Please approve the sample request, then I can continue.");
    // The fold sits above the lifted narration; earlier narration stays folded away.
    expect(fold.compareDocumentPosition(narration) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(
      screen.queryByText("Let me check the workspace configuration first."),
    ).not.toBeInTheDocument();

    // Once the trailing answer starts streaming, the narration rejoins the fold.
    pushTaskMessage(qc, taskMsg(5, "text", { content: "All checks passed." }));
    expect(await screen.findByText("All checks passed.")).toBeInTheDocument();
    expect(
      screen.queryByText("Please approve the sample request, then I can continue."),
    ).not.toBeInTheDocument();

    // Expanding the fold keeps both earlier narrations readable as history.
    fireEvent.click(await screen.findByText("5 steps"));
    expect(
      screen.getByText("Let me check the workspace configuration first."),
    ).toBeInTheDocument();
    expect(
      screen.getByText("Please approve the sample request, then I can continue."),
    ).toBeInTheDocument();
  });

  it("keeps the lifted narration below the fold when only whitespace streams after a tool", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", { tool: "Read", input: { path: "/tmp/x" } }),
      taskMsg(1, "text", { content: "Please approve the sample request, then I can continue." }),
      taskMsg(2, "tool_use", { tool: "Bash", input: { command: "pnpm run synthetic-check" } }),
    ]);
    render(sessionView(qc)([], { task_id: TASK_ID, status: "running" }));

    await screen.findByText("2 steps");
    await screen.findByText("Please approve the sample request, then I can continue.");

    // Whitespace after the last tool lands in `final`, but it is not an
    // answer yet: the narration must stay lifted and no empty answer block
    // may appear.
    pushTaskMessage(qc, taskMsg(3, "text", { content: "\n\n" }));
    // Let the query cache notify the row before asserting on it.
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    const fold = screen.getByText("2 steps").closest("button")!;
    expect(fold).toHaveAttribute("aria-expanded", "false");
    const narration = screen.getByText("Please approve the sample request, then I can continue.");
    expect(fold.compareDocumentPosition(narration) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(narration.closest("[data-slot='collapsible-content']")).toBeNull();
  });

  it("applies an embedded surface content transform to streamed text", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "text", {
        content:
          "Draft ready.\n<agent_draft>{\"name\":\"Hidden protocol\"}</agent_draft>",
      }),
    ]);

    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[]}
            pendingTask={{ task_id: TASK_ID, status: "running" }}
            availability="online"
            transformContent={(content) =>
              content.replace(
                /<agent_draft>[\s\S]*?<\/agent_draft>/g,
                "",
              )
            }
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("Draft ready.")).toBeInTheDocument();
    expect(screen.queryByText(/Hidden protocol/)).not.toBeInTheDocument();
  });

  it("hides a partial quick-actions protocol footer while text streams", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "text", {
        content:
          "Draft ready.\n```quick-actions\n[{\"label\":\"Hidden suggestion\"",
      }),
    ]);

    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[]}
            pendingTask={{ task_id: TASK_ID, status: "running" }}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("Draft ready.")).toBeInTheDocument();
    expect(screen.queryByText(/Hidden suggestion/)).not.toBeInTheDocument();
  });

  it("keeps attachments visible when a settled content transform removes their inline reference", async () => {
    const attachmentId = "11111111-2222-3333-4444-555555555555";
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[{
              id: "transformed-attachment",
              chat_session_id: "session-1",
              role: "assistant",
              content:
                `<agent_draft>!file[report.pdf](/api/attachments/${attachmentId}/download)</agent_draft>` +
                "Visible answer",
              task_id: null,
              created_at: "2026-09-17T00:00:00Z",
              attachments: [pdfAttachment(attachmentId)],
            }]}
            pendingTask={null}
            availability="online"
            transformContent={(content) =>
              content.replace(/<agent_draft>[\s\S]*<\/agent_draft>/, "")
            }
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("Visible answer")).toBeInTheDocument();
    expect(screen.getByText("report.pdf")).toBeInTheDocument();
  });

  it("does not offer Copy for an attachment-only reply", async () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[{
              id: "attachment-only",
              chat_session_id: "session-1",
              role: "assistant",
              content: "",
              task_id: null,
              created_at: "2026-09-17T00:00:00Z",
              attachments: [
                pdfAttachment("11111111-2222-3333-4444-555555555555"),
              ],
            }]}
            pendingTask={null}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("report.pdf")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Copy" })).not.toBeInTheDocument();
  });

  it("renders the canonical settled answer while retaining process narration", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "text", { content: "first timeline fragment" }),
      taskMsg(1, "thinking", { content: "checking" }),
      taskMsg(2, "text", { content: "second timeline fragment" }),
    ]);

    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[{
              id: "settled-answer",
              chat_session_id: "session-1",
              role: "assistant",
              content: "Complete canonical answer",
              task_id: TASK_ID,
              created_at: "2026-09-17T00:00:00Z",
            }]}
            pendingTask={null}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("Complete canonical answer")).toBeInTheDocument();
    expect(screen.getAllByText("Complete canonical answer")).toHaveLength(1);
    const foldTrigger = screen.getByText("1 step");
    expect(screen.queryByText("first timeline fragment")).not.toBeInTheDocument();
    expect(screen.queryByText("second timeline fragment")).not.toBeInTheDocument();

    fireEvent.click(foldTrigger);
    expect(screen.getByText("first timeline fragment")).toBeInTheDocument();
    expect(screen.queryByText("second timeline fragment")).not.toBeInTheDocument();
    expect(screen.getAllByText("Complete canonical answer")).toHaveLength(1);
  });

  it("keeps the answer node mounted across the live-to-settled handoff", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", { tool: "Read", input: { path: "/tmp/x" } }),
      taskMsg(1, "text", { content: "Intermediate narration" }),
      taskMsg(2, "thinking", { content: "Checking the result" }),
      taskMsg(3, "text", { content: "Stable final answer" }),
    ]);

    const view = sessionView(qc);
    const { rerender } = render(
      view([], { task_id: TASK_ID, status: "running" }),
    );
    const answerBefore = await screen.findByText("Stable final answer");
    const streamingFold = screen.getByText("3 steps").closest("button");
    expect(streamingFold).toHaveAttribute("aria-expanded", "false");
    expect(streamingFold).toHaveTextContent("Checking the result");

    rerender(view([{
      id: "persisted-answer",
      chat_session_id: "session-1",
      role: "assistant",
      content: "Stable final answer",
      task_id: TASK_ID,
      created_at: "2026-09-17T00:00:00Z",
    }], null));

    expect(await screen.findByText("Stable final answer")).toBe(answerBefore);
    expect(screen.getByText("3 steps")).toBeInTheDocument();
    expect(screen.queryByText("Intermediate narration")).not.toBeInTheDocument();
  });
});

describe("ChatMessageList tool rows (#8835 regression)", () => {
  // An HTTP-proxy MCP tool (treg's `call`) passes `query` as an object of URL
  // parameters. The row summary returned it as-is, React threw on an object
  // child, and expanding the settled fold took down the whole chat.
  it("expands a settled fold whose tool input carries non-string summary fields", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", {
        tool: "mcp__treg__call",
        input: {
          endpoint_id: "zerobounce.people.email.verify",
          query: { email: "a@example.com" },
        },
      }),
      taskMsg(1, "tool_result", {
        tool: "mcp__treg__call",
        output: "{\"status\": 200, \"body\": {\"email_status\": \"Verified\"}}",
      }),
      taskMsg(2, "tool_use", { tool: "Read", input: { path: { dir: "/tmp" } } }),
    ]);

    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[{
              id: "settled-answer",
              chat_session_id: "session-1",
              role: "assistant",
              content: "The email is verified.",
              task_id: TASK_ID,
              created_at: "2026-09-25T00:00:00Z",
            }]}
            pendingTask={null}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    fireEvent.click(await screen.findByText("3 steps"));

    expect(screen.getByText("mcp__treg__call")).toBeInTheDocument();
    expect(screen.getByText("zerobounce.people.email.verify")).toBeInTheDocument();
    expect(screen.getByText("Read")).toBeInTheDocument();
  });

  it("localizes the multi-file patch summary", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", {
        tool: "apply_patch",
        input: {
          changes: [
            { path: "src/a.go", kind: "update", diff: "@@\n+x" },
            { path: "src/b.go", kind: "add", content: "y" },
          ],
        },
      }),
    ]);

    render(
      <I18nProvider
        locale="zh-Hans"
        resources={{ "zh-Hans": { chat: zhHansChat, agents: zhHansAgents } }}
      >
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[]}
            pendingTask={{ task_id: TASK_ID, status: "running" }}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("src/a.go，另有 1 个文件")).toBeInTheDocument();
  });
});

describe("ChatMessageList command tool rows", () => {
  it("shows a clipped tool name and summary on focus and keeps the row expandable", async () => {
    const tool = "mcp__company-knowledge-base__search_documents_with_filters";
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", { tool, input: { query: "release checklist" } }),
    ]);
    render(
      <TooltipProvider>
        <I18nProvider locale="en" resources={TEST_RESOURCES}>
          <QueryClientProvider client={qc}>
            <ChatMessageList messages={[]} pendingTask={{ task_id: TASK_ID, status: "running" }} availability="online" />
          </QueryClientProvider>
        </I18nProvider>
      </TooltipProvider>,
    );
    fireEvent.click(await screen.findByText("1 step"));
    const trigger = screen.getByRole("button", { name: /^mcp__company-knowledge-base__search_documents_with_filters/ });
    const label = trigger.querySelector<HTMLElement>("span.font-medium")!;
    label.style.overflowX = "hidden";
    Object.defineProperties(label, {
      scrollWidth: { value: 360 },
      clientWidth: { value: 120 },
    });

    await act(async () => { trigger.focus(); });
    expect(trigger).toHaveFocus();
    expect(document.querySelector("[data-slot='tooltip-content']")).toHaveTextContent(`${tool} · release checklist`);

    fireEvent.click(trigger);
    expect(trigger).toHaveAttribute("aria-expanded", "true");
  });

  it("reveals the full fold header summary in a tooltip when the header truncates", async () => {
    const tool = "mcp__company-knowledge-base__search_documents_with_filters";
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", { tool, input: { query: "release checklist" } }),
    ]);
    render(
      <TooltipProvider>
        <I18nProvider locale="en" resources={TEST_RESOURCES}>
          <QueryClientProvider client={qc}>
            <ChatMessageList messages={[]} pendingTask={{ task_id: TASK_ID, status: "running" }} availability="online" />
          </QueryClientProvider>
        </I18nProvider>
      </TooltipProvider>,
    );
    const trigger = (await screen.findByText("1 step")).closest("button")!;
    expect(trigger).toHaveAttribute("aria-expanded", "false");
    const label = trigger.querySelector<HTMLElement>("span.truncate")!;
    label.style.overflowX = "hidden";
    Object.defineProperties(label, {
      scrollWidth: { value: 360 },
      clientWidth: { value: 120 },
    });

    await act(async () => { trigger.focus(); });
    expect(trigger).toHaveFocus();
    expect(document.querySelector("[data-slot='tooltip-content']")).toHaveTextContent(`${tool} · release checklist`);
  });

  it("shows a command line by line, not as escaped JSON", async () => {
    const qc = new QueryClient();
    qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
      taskMsg(0, "tool_use", {
        tool: "Bash",
        input: { command: "pnpm test\npnpm lint", description: "Run checks" },
      }),
    ]);

    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[]}
            pendingTask={{ task_id: TASK_ID, status: "running" }}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    fireEvent.click(await screen.findByText("1 step"));
    fireEvent.click(screen.getByRole("button", { name: /^Bash/ }));

    // Match the raw text: the default matcher collapses the newline that this
    // test is about.
    const command = Array.from(document.querySelectorAll("pre > div")).find(
      (line) => line.textContent === "pnpm test\npnpm lint",
    );
    expect(command).toHaveClass("text-foreground");
    // Same capped, scrolling box as the panel's other inputs and results.
    expect(command?.parentElement).toHaveClass("max-h-32", "overflow-auto");
    expect(screen.queryByText(/"command":/)).not.toBeInTheDocument();
    expect(command?.nextElementSibling?.textContent).toContain('"description": "Run checks"');
  });
});

describe("ChatMessageList footer spacing", () => {
  it("keeps the bottom inset when no task is pending", () => {
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "assistant-idle",
                chat_session_id: "session-idle",
                role: "assistant",
                content: "Idle reply",
                task_id: null,
                created_at: "2026-08-12T00:00:00Z",
              },
            ]}
            pendingTask={null}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    const list = container.querySelector("[data-row-key]")?.parentElement;
    expect(list?.lastElementChild).toHaveClass("pb-4");
    expect(screen.queryByText(/working|queued/i)).not.toBeInTheDocument();
  });
});

describe("ChatMessageList quick actions", () => {
  it("renders up to three suggestions and sends the hidden prompt", async () => {
    const qc = new QueryClient();
    const onQuickAction = vi.fn();
    const quickActions = [
      { label: "Draft the brief", prompt: "Draft the complete launch brief", primary: true },
      { label: "Make a checklist", prompt: "Create a two-week launch checklist" },
      { label: "Define success", prompt: "Define the activation success metric" },
    ];

    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[{
              id: "assistant-1",
              chat_session_id: "session-1",
              role: "assistant",
              content: "The plan is ready.",
              task_id: null,
              created_at: "2026-07-22T00:00:00Z",
              quick_actions: quickActions,
            }]}
            pendingTask={null}
            availability="online"
            onQuickAction={onQuickAction}
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByRole("button", { name: "Draft the brief" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Make a checklist" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Define success" })).toBeEnabled();
    fireEvent.click(screen.getByRole("button", { name: "Draft the brief" }));
    expect(onQuickAction).toHaveBeenCalledWith(quickActions[0]);
  });

  it("disables suggestions while another reply is running", async () => {
    const qc = new QueryClient();
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[{
              id: "assistant-1",
              chat_session_id: "session-1",
              role: "assistant",
              content: "Ready.",
              task_id: null,
              created_at: "2026-07-22T00:00:00Z",
              quick_actions: [{ label: "Continue", prompt: "Continue" }],
            }]}
            pendingTask={null}
            availability="online"
            onQuickAction={vi.fn()}
            quickActionsDisabled
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByRole("button", { name: "Continue" })).toBeDisabled();
  });
});

describe("ChatMessageList quick action card (#11756)", () => {
  const action = {
    label: "Implement it",
    prompt: "Help me implement this approach",
    primary: true,
  };

  function renderWithAction(props: {
    onQuickAction?: (quickAction: ChatQuickAction) => void;
    onEditQuickAction?: (quickAction: ChatQuickAction) => void;
  }) {
    return render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[{
              id: "assistant-1",
              chat_session_id: "session-1",
              role: "assistant",
              content: "The plan is ready.",
              task_id: null,
              created_at: "2026-07-22T00:00:00Z",
              quick_actions: [action],
            }]}
            pendingTask={null}
            availability="online"
            onQuickAction={props.onQuickAction ?? vi.fn()}
            onEditQuickAction={props.onEditQuickAction}
          />
        </QueryClientProvider>
      </I18nProvider>,
    );
  }

  async function openCard() {
    const user = userEvent.setup();
    await user.hover(await screen.findByRole("button", { name: "Implement it" }));
    await screen.findByText(action.prompt, {}, { timeout: 2000 });
    return user;
  }

  it("shows the full prompt and edits it without sending", async () => {
    const onQuickAction = vi.fn();
    const onEditQuickAction = vi.fn();
    renderWithAction({ onQuickAction, onEditQuickAction });

    const user = await openCard();
    await user.click(screen.getByRole("button", { name: "Edit" }));
    expect(onEditQuickAction).toHaveBeenCalledWith(action);
    expect(onQuickAction).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.queryByText(action.prompt)).not.toBeInTheDocument());
  });

  it("sends the full prompt from the card", async () => {
    const onQuickAction = vi.fn();
    const onEditQuickAction = vi.fn();
    renderWithAction({ onQuickAction, onEditQuickAction });

    const user = await openCard();
    await user.click(screen.getByRole("button", { name: "Send" }));
    expect(onQuickAction).toHaveBeenCalledWith(action);
    expect(onEditQuickAction).not.toHaveBeenCalled();
  });

  it("still sends on a plain click and edits on shift-click", async () => {
    const onQuickAction = vi.fn();
    const onEditQuickAction = vi.fn();
    renderWithAction({ onQuickAction, onEditQuickAction });

    const pill = await screen.findByRole("button", { name: "Implement it" });
    fireEvent.click(pill, { shiftKey: true });
    expect(onEditQuickAction).toHaveBeenCalledWith(action);
    expect(onQuickAction).not.toHaveBeenCalled();

    fireEvent.click(pill);
    expect(onQuickAction).toHaveBeenCalledWith(action);
    expect(onEditQuickAction).toHaveBeenCalledTimes(1);
  });

  it("offers only Send where the surface has no composer to edit in", async () => {
    const onQuickAction = vi.fn();
    renderWithAction({ onQuickAction });

    await openCard();
    expect(screen.queryByRole("button", { name: "Edit" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Send" })).toBeEnabled();

    fireEvent.click(screen.getByRole("button", { name: "Implement it" }), { shiftKey: true });
    expect(onQuickAction).toHaveBeenCalledWith(action);
  });
});

describe("ChatMessageList quick actions skeleton", () => {
  const assistantMessage = {
    id: "assistant-1",
    chat_session_id: "session-1",
    role: "assistant" as const,
    content: "The plan is ready.",
    task_id: null,
    created_at: "2026-07-22T00:00:00Z",
  };

  it("renders chip skeletons for the message awaiting its supplement", () => {
    const qc = new QueryClient();
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[assistantMessage]}
            pendingTask={null}
            availability="online"
            onQuickAction={vi.fn()}
            quickActionsPendingMessageId="assistant-1"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );
    expect(container.querySelectorAll('[aria-hidden] [data-slot="skeleton"]').length).toBeGreaterThan(0);
    expect(screen.queryByRole("button", { name: /suggested/i })).toBeNull();
  });

  it("shows no skeleton for other messages or without onQuickAction", () => {
    const qc = new QueryClient();
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={qc}>
          <ChatMessageList
            messages={[assistantMessage]}
            pendingTask={null}
            availability="online"
            quickActionsPendingMessageId="assistant-1"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );
    expect(container.querySelector('[aria-hidden] [data-slot="skeleton"]')).toBeNull();
  });
});

describe("ChatMessageList reply timing caption", () => {
  // Built from local components so the caption is stable in any host timezone.
  // The fork (CHE-1871, FORK-FEATURES C19) prints message times in the reader's
  // locale beside the caption, so the expected text uses the same formatter.
  const now = new Date();
  const todayAt = (h: number, m: number) =>
    new Date(now.getFullYear(), now.getMonth(), now.getDate(), h, m).toISOString();
  const clock = (iso: string) => new Intl.DateTimeFormat(undefined, { timeStyle: "short" }).format(new Date(iso));

  it("shows the wall-clock time beside the elapsed caption", async () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[{
              id: "timed-reply",
              chat_session_id: "s1",
              role: "assistant",
              content: "Done.",
              task_id: null,
              created_at: todayAt(14, 32),
              elapsed_ms: 38000,
            }]}
            pendingTask={null}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("Replied in 38s")).toBeInTheDocument();
    expect(screen.getByText(clock(todayAt(14, 32)))).toBeInTheDocument();
  });

  it("shows the time alone for legacy replies without elapsed_ms", async () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[{
              id: "legacy-reply",
              chat_session_id: "s1",
              role: "assistant",
              content: "Done.",
              task_id: null,
              created_at: todayAt(14, 32),
            }]}
            pendingTask={null}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(clock(todayAt(14, 32)))).toBeInTheDocument();
    expect(screen.queryByText(/Replied in/)).not.toBeInTheDocument();
  });

  it("timestamps failed replies", async () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[{
              id: "failed-reply",
              chat_session_id: "s1",
              role: "assistant",
              content: "boom",
              task_id: null,
              created_at: todayAt(14, 32),
              elapsed_ms: 12000,
              failure_reason: "manual",
            }]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Failed after 12s · ${clock(todayAt(14, 32))}`)).toBeInTheDocument();
  });
});

describe("ChatMessageList onboarding kickoff", () => {
  it("hides the product-authored kickoff while rendering Mika's reply", async () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "kickoff",
                chat_session_id: "s1",
                role: "user",
                content: "INTERNAL ONBOARDING PROMPT",
                task_id: TASK_ID,
                created_at: new Date(0).toISOString(),
                message_kind: "onboarding_kickoff",
              },
              {
                id: "reply",
                chat_session_id: "s1",
                role: "assistant",
                content: "Hi, I'm Mika.",
                task_id: TASK_ID,
                created_at: new Date(1).toISOString(),
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("Hi, I'm Mika.")).toBeInTheDocument();
    expect(
      screen.queryByText("INTERNAL ONBOARDING PROMPT"),
    ).not.toBeInTheDocument();
  });
});

describe("ChatMessageList wakeup turns", () => {
  it("renders the wakeup input as a divider and the creating reply's card", async () => {
    const now = Date.now();
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "promise",
                chat_session_id: "s1",
                role: "assistant",
                content: "I'll tell you when it merges.",
                task_id: "task-1",
                created_at: new Date(0).toISOString(),
              },
              {
                id: "wake-input",
                chat_session_id: "s1",
                role: "user",
                content: "",
                task_id: "task-2",
                created_at: new Date(1).toISOString(),
                message_kind: "wakeup",
                wakeup_id: "w-1",
              },
              {
                id: "report",
                chat_session_id: "s1",
                role: "assistant",
                content: "It merged.",
                task_id: "task-2",
                created_at: new Date(2).toISOString(),
              },
            ]}
            wakeups={[
              {
                id: "w-1",
                chat_session_id: "s1",
                agent_id: "agent-1",
                title: "PR #42 merged",
                instruction: "Report",
                kind: "condition",
                interval_seconds: null,
                fire_at: null,
                next_eval_at: new Date(now).toISOString(),
                expires_at: new Date(now).toISOString(),
                status: "fired",
                end_reason: "condition",
                ended_at: new Date(now).toISOString(),
                check_count: 0,
                last_check_note: null,
                last_checked_at: null,
                last_task_id: "task-2",
                last_fired_at: new Date(now).toISOString(),
                last_error: null,
                source_message_id: null,
                source_task_id: "task-1",
                created_at: new Date(now).toISOString(),
                updated_at: new Date(now).toISOString(),
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText("It merged.")).toBeInTheDocument();
    expect(screen.getByText("Back to report · it happened · PR #42 merged")).toBeInTheDocument();
    expect(screen.getByText("Will report back: PR #42 merged")).toBeInTheDocument();
    expect(screen.getByText("Reported back")).toBeInTheDocument();
    expect(document.querySelectorAll('[data-mc="chat-bubble"]')).toHaveLength(0);
  });
});

describe("ChatMessageList channel quote presentation", () => {
  it("renders channel quote content semantically without exposing protocol metadata", async () => {
    const content =
      "> The image contains a celebration emoji.\n\n" +
      "Can you still see this image?";

    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "channel-user-message",
                chat_session_id: "s1",
                role: "user",
                content,
                task_id: TASK_ID,
                created_at: new Date(0).toISOString(),
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    const quote = await screen.findByText("The image contains a celebration emoji.");
    expect(quote.closest("blockquote")).not.toBeNull();
    expect(screen.getByText("Can you still see this image?")).toBeInTheDocument();
    expect(container).not.toHaveTextContent("quoted_message");
    expect(container).not.toHaveTextContent("private-message-id");
    expect(container).not.toHaveTextContent("private-platform-id");
  });

  it("renders a structured channel quote as a semantic list", async () => {
    const content =
      "> Any heading:\n>\n" +
      "> - Plain text item\n" +
      "> - Another item\n" +
      "> - [Labeled reference](https://example.com/reference)\n\n" +
      "Verify this information";

    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "channel-source-list",
                chat_session_id: "s1",
                role: "user",
                content,
                task_id: TASK_ID,
                created_at: new Date(0).toISOString(),
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    const quote = container.querySelector("blockquote");
    expect(quote).not.toBeNull();
    expect(await screen.findByText("Any heading:")).toBeInTheDocument();
    expect(quote?.querySelectorAll("li")).toHaveLength(3);
    expect(quote?.querySelector('a[href="https://example.com/reference"]')).toHaveTextContent(
      "Labeled reference",
    );
    expect(screen.getByText("Verify this information")).toBeInTheDocument();
  });

  it("keeps text around quoted RichText media and separates current RichText", async () => {
    const content =
      "> Quoted rich text before\n>\n" +
      "> ![Quoted image](https://example.com/quoted.png)\n>\n" +
      "> Quoted rich text after\n\n" +
      "Current rich text\n\n" +
      "![Current image](https://example.com/current.png)";

    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "channel-rich-text",
                chat_session_id: "s1",
                role: "user",
                content,
                task_id: TASK_ID,
                created_at: new Date(0).toISOString(),
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );

    const quote = container.querySelector("blockquote");
    expect(quote).not.toBeNull();
    expect(quote).toHaveTextContent("Quoted rich text before");
    expect(quote).toHaveTextContent("Quoted rich text after");
    expect(quote?.querySelector('img[alt="Quoted image"]')).not.toBeNull();
    expect(quote?.querySelector('img[alt="Current image"]')).toBeNull();
    expect(screen.getByText("Current rich text")).toBeInTheDocument();
    expect(container.querySelector('img[alt="Current image"]')).not.toBeNull();
  });
});

describe("ChatMessageList failure copy (MUL-5370 regression)", () => {
  // The backend moved to the refined taxonomy (agent_error.*) in MUL-2946 but
  // the copy map stayed on the six coarse values, so an exact-key lookup
  // missed every refined reason and fell through to the generic fallback.
  // A user whose skill bundle download stalled was told only "Something went
  // wrong", and the maintainer debugging it had nothing better to go on.
  function renderFailure(reason: string) {
    return render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "m1",
                chat_session_id: "s1",
                role: "assistant",
                content: "skill bundle unavailable: skill \"x\"",
                task_id: null,
                created_at: new Date(0).toISOString(),
                failure_reason: reason,
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );
  }

  const FALLBACK = enChat.message_list.failure.fallback;

  it("explains revoked access with a rebind action rather than a generic retry", async () => {
    renderFailure("runtime_access_revoked");
    expect(await screen.findByText(enChat.message_list.failure.runtime_access_revoked)).toBeInTheDocument();
    expect(screen.queryByText(FALLBACK)).not.toBeInTheDocument();
  });

  it("renders dedicated copy for a stalled skill bundle download", async () => {
    renderFailure("skill_bundle_unavailable");
    expect(
      await screen.findByText(enChat.message_list.failure.skill_bundle_unavailable),
    ).toBeInTheDocument();
    expect(screen.queryByText(FALLBACK)).not.toBeInTheDocument();
  });

  it("renders dedicated copy for a failed environment preparation", async () => {
    // #7913. Without an entry of its own this reason has no agent_error
    // family to degrade into, so it would land on the generic fallback —
    // and the one thing the reader needs to know is that the problem is on
    // the machine running the agent, which the fallback cannot say.
    renderFailure("environment_prepare_failed");
    expect(
      await screen.findByText(
        enChat.message_list.failure.environment_prepare_failed,
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(FALLBACK)).not.toBeInTheDocument();
  });

  it("tells the reader to restore or relink a deleted project folder", async () => {
    // MUL-9665. The reason has no agent_error family to degrade into, so
    // without an entry it would land on the generic fallback, which cannot
    // say the folder is gone or where to fix it.
    renderFailure("local_directory_missing");
    expect(
      await screen.findByText(enChat.message_list.failure.local_directory_missing),
    ).toBeInTheDocument();
    expect(screen.queryByText(FALLBACK)).not.toBeInTheDocument();
  });

  it("renders dedicated recovery copy for persisted runtime access denial", async () => {
    renderFailure("runtime_access_denied");
    expect(
      await screen.findByText(enChat.message_list.failure.runtime_access_denied),
    ).toBeInTheDocument();
    expect(screen.queryByText(FALLBACK)).not.toBeInTheDocument();
  });

  it("renders dedicated copy for a refined reason the map names", async () => {
    renderFailure("agent_error.provider_network");
    expect(
      await screen.findByText(enChat.message_list.failure.provider_network),
    ).toBeInTheDocument();
  });

  it("tells the member to pick another model, not to sign in, when the model is unavailable", async () => {
    renderFailure("agent_error.model_not_found_or_unavailable");
    const copy = enChat.message_list.failure.model_not_found_or_unavailable;
    expect(await screen.findByText(copy)).toBeInTheDocument();
    expect(copy).not.toMatch(/sign in/i);
    expect(screen.queryByText(FALLBACK)).not.toBeInTheDocument();
  });

  it("shows content-filter guidance instead of network recovery (GH #11978)", async () => {
    renderFailure("agent_error.provider_content_filter");
    expect(
      await screen.findByText(enChat.message_list.failure.provider_content_filter),
    ).toBeInTheDocument();
    expect(
      screen.queryByText(enChat.message_list.failure.provider_network),
    ).not.toBeInTheDocument();
  });
  it("degrades an unnamed refined reason to its agent_error family", async () => {
    renderFailure("agent_error.unknown");
    expect(
      await screen.findByText(enChat.message_list.failure.agent_error),
    ).toBeInTheDocument();
    expect(screen.queryByText(FALLBACK)).not.toBeInTheDocument();
  });

  it("degrades a reason newer than this build to its agent_error family", async () => {
    renderFailure("agent_error.some_future_bucket");
    expect(
      await screen.findByText(enChat.message_list.failure.agent_error),
    ).toBeInTheDocument();
  });

  it("still falls back when neither the reason nor its family is known", async () => {
    renderFailure("something_entirely_new");
    expect(await screen.findByText(FALLBACK)).toBeInTheDocument();
  });
});

describe("ChatMessageList onboarding starter cards", () => {
  // The opening self-describes: the completion path stamps Mika's reply to the
  // hidden kickoff with message_kind "onboarding_opening" (the kickoff row
  // itself never reaches clients).
  const opening = {
    id: "opening",
    chat_session_id: "s1",
    role: "assistant" as const,
    content: "Hi, I'm Mika.",
    task_id: null,
    created_at: new Date(1).toISOString(),
    message_kind: "onboarding_opening" as const,
    quick_actions: [{ label: "LLM chip", prompt: "llm prompt" }],
  };

  function renderCards(overrides: Partial<Parameters<typeof ChatMessageList>[0]> = {}) {
    return render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[opening]}
            pendingTask={null}
            availability="online"
            onQuickAction={vi.fn()}
            {...overrides}
          />
        </QueryClientProvider>
      </I18nProvider>,
    );
  }

  it("renders the three cards under the opening and hides that turn's chips", async () => {
    renderCards();
    expect(
      await screen.findByRole("button", { name: "Get a board up in minutes" }),
    ).toBeEnabled();
    expect(screen.getByRole("button", { name: "Hand me one thing first" })).toBeEnabled();
    expect(
      screen.getByRole("button", { name: "Let the daily digest write itself" }),
    ).toBeEnabled();
    // The cards own the opening's suggestion strip — no chip row beside them.
    expect(screen.queryByRole("button", { name: "LLM chip" })).toBeNull();
    expect(screen.queryByText("Follow-up questions")).toBeNull();
  });

  it("sends the card's fixed prompt through the quick-action path", async () => {
    const onQuickAction = vi.fn();
    renderCards({ onQuickAction });
    fireEvent.click(
      await screen.findByRole("button", { name: "Get a board up in minutes" }),
    );
    expect(onQuickAction).toHaveBeenCalledWith({
      label: "Get a board up in minutes",
      prompt: "Turn our current goals into a project board",
    });
  });

  it("follows the chips' disabled rule while a task runs", async () => {
    renderCards({ quickActionsDisabled: true });
    expect(
      await screen.findByRole("button", { name: "Get a board up in minutes" }),
    ).toBeDisabled();
  });

  it("renders ordinary chips, not cards, for an unstamped assistant turn", async () => {
    renderCards({ messages: [{ ...opening, message_kind: "message" as const }] });
    expect(await screen.findByRole("button", { name: "LLM chip" })).toBeEnabled();
    expect(
      screen.queryByRole("button", { name: "Get a board up in minutes" }),
    ).toBeNull();
  });

  it("attaches cards only to the stamped opening; later turns keep chips", async () => {
    const followUp = {
      id: "follow-up",
      chat_session_id: "s1",
      role: "assistant" as const,
      content: "Anything else?",
      task_id: null,
      created_at: new Date(2).toISOString(),
      quick_actions: [{ label: "Later chip", prompt: "later" }],
    };
    renderCards({ messages: [opening, followUp] });
    expect(
      await screen.findByRole("button", { name: "Get a board up in minutes" }),
    ).toBeEnabled();
    expect(screen.getByRole("button", { name: "Later chip" })).toBeEnabled();
  });
});

// CHE-10140: a server-authored runtime model change renders as a muted note,
// never as an assistant reply and never with the compaction divider.
describe("ChatMessageList model change notice", () => {
  const notice = {
    id: "model-notice", chat_session_id: "44444444-4444-4444-8444-444444444444", role: "assistant" as const,
    content: "Runtime is retrying Opus 5.5 → Opus 4.8. Reason: provider safety classification cyber. Scope: session.",
    message_kind: "model_change_notice", task_id: null, created_at: "2026-10-16T00:00:00Z",
  } as unknown as ChatMessage;

  it("shows the announcement once as a muted note without a divider", () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList messages={[notice]} pendingTask={null} availability="online" />
        </QueryClientProvider>
      </I18nProvider>,
    );
    const notes = screen.getAllByRole("note");
    expect(notes).toHaveLength(1);
    expect(notes[0]).toHaveTextContent(notice.content);
    expect(notes[0]).toHaveClass("text-muted-foreground");
    expect(screen.queryByRole("separator")).toBeNull();
  });
});

// CHE-1807: the server-authored reason for an automatic compaction renders as a
// muted note, never as an assistant reply.
describe("ChatMessageList compact notice", () => {
  const notice = {
    id: "notice", chat_session_id: "44444444-4444-4444-8444-444444444444", role: "assistant" as const,
    content: "Compacted in this DM at 164k tokens (limit 160k). Earlier messages are summarized below.",
    message_kind: "compact_notice", task_id: null, created_at: "2026-10-16T00:00:00Z",
  } as unknown as ChatMessage;

  it("shows the reason as a muted note", () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <WorkspaceSlugProvider slug="acme">
          <NavigationProvider value={{ push: vi.fn(), replace: vi.fn(), back: vi.fn(), pathname: "/acme/chat", searchParams: new URLSearchParams(), hash: "", getShareableUrl: (path) => path }}>
            <QueryClientProvider client={new QueryClient()}>
              <ChatMessageList messages={[notice]} pendingTask={null} availability="online" />
            </QueryClientProvider>
          </NavigationProvider>
        </WorkspaceSlugProvider>
      </I18nProvider>,
    );

    const note = screen.getByRole("note");
    expect(note).toHaveTextContent("Compacted in this DM at 164k tokens (limit 160k). Earlier messages are summarized below.");
    expect(note).toHaveClass("text-muted-foreground");
  });

  // CHE-4438: a full-width divider marks the compaction point; above it is the
  // old session, below it the new one.
  it("draws a divider labelled with time and tokens at the compaction point", () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList messages={[notice]} pendingTask={null} availability="online" />
        </QueryClientProvider>
      </I18nProvider>,
    );
    const divider = screen.getByRole("separator");
    expect(divider).toHaveTextContent(/^Compacted · \d{2}:\d{2} \S+ · 164k tokens$/);
    expect(divider).toHaveClass("w-full");
  });

  // CHE-9935: the server's mid-turn notice reads "Compacted mid-turn at Xk tokens (kept Yk)".
  it.each([
    ["with token counts", "Compacted mid-turn at 397k tokens (kept 31k). Earlier details may be lost.", /^Compacted · \d{2}:\d{2} \S+ · 397k tokens$/],
    ["without token counts", "Compacted mid-turn. Earlier details may be lost.", /^Compacted · \d{2}:\d{2} \S+$/],
  ])("draws the divider for a mid-turn compaction notice %s", (_name, content, label) => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList messages={[{ ...notice, content }]} pendingTask={null} availability="online" />
        </QueryClientProvider>
      </I18nProvider>,
    );
    expect(screen.getByRole("separator")).toHaveTextContent(label);
    expect(screen.getByRole("note")).toHaveTextContent(content);
  });

  it.each([
    "Preset set to fast for the next run.",
    "Auto-compact failed (failed). Type /compact to retry.",
  ])("draws no divider on a notice that is not a compaction: %s", (content) => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList messages={[{ ...notice, content }]} pendingTask={null} availability="online" />
        </QueryClientProvider>
      </I18nProvider>,
    );
    expect(screen.queryByRole("separator")).toBeNull();
    expect(screen.getByRole("note")).toHaveTextContent(content);
  });
});

describe("ChatMessageList row keys (CHE-3329)", () => {
  // A compact turn persists two assistant messages under one task_id: the
  // compaction summary and the reply.
  const pair = [
    {
      id: "summary", chat_session_id: "s", role: "assistant" as const, content: "SUMMARY-TEXT",
      message_kind: "compaction_summary", task_id: TASK_ID, created_at: "2026-10-16T00:00:00Z",
    },
    {
      id: "reply", chat_session_id: "s", role: "assistant" as const, content: "REPLY-TEXT",
      message_kind: "message", task_id: TASK_ID, created_at: "2026-10-16T00:00:01Z",
    },
  ] as unknown as ChatMessage[];

  it("gives two assistant messages sharing a task_id distinct row keys", () => {
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList messages={pair} pendingTask={null} availability="online" />
        </QueryClientProvider>
      </I18nProvider>,
    );
    const keys = [...container.querySelectorAll("[data-row-key]")].map((el) => el.getAttribute("data-row-key"));
    expect(new Set(keys).size).toBe(keys.length);
    // CHE-4438: the summary is folded behind a row; the reply stays visible.
    expect(screen.queryByText("SUMMARY-TEXT")).toBeNull();
    expect(screen.getByRole("button", { name: /Summary for the agent/ })).toBeInTheDocument();
    expect(screen.getByText("REPLY-TEXT")).toBeInTheDocument();
    expect(error.mock.calls.filter(([m]) => String(m).includes("same key"))).toHaveLength(0);
    error.mockRestore();
  });

  it("keeps the task key on the one reply that inherits the live row", () => {
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList messages={pair} pendingTask={null} availability="online" />
        </QueryClientProvider>
      </I18nProvider>,
    );
    const keys = [...container.querySelectorAll("[data-row-key]")].map((el) => el.getAttribute("data-row-key"));
    expect(keys).toEqual(["summary", `task:${TASK_ID}`]);
  });
});

describe("ChatMessageList message timestamps (CHE-1871)", () => {
  const at = (iso: string) => new Date(iso);
  const clock = (iso: string) => new Intl.DateTimeFormat(undefined, { timeStyle: "short" }).format(at(iso));
  const msg = (id: string, role: "user" | "assistant", created_at: string): ChatMessage => ({
    id, chat_session_id: "s1", role, content: `body ${id}`, task_id: null, created_at,
  });

  function renderStamped(messages: ChatMessage[]) {
    return render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList messages={messages} pendingTask={undefined} availability="online" />
        </QueryClientProvider>
      </I18nProvider>,
    );
  }

  it("shows each user and assistant bubble's send time in the client locale", () => {
    const { container } = renderStamped([
      msg("u1", "user", "2026-10-20T04:20:00Z"),
      msg("a1", "assistant", "2026-10-20T04:21:00Z"),
    ]);
    const times = Array.from(container.querySelectorAll("time[datetime]"));
    const bubbleTimes = times.filter((el) => el.hasAttribute("data-message-time"));
    expect(bubbleTimes.map((el) => el.textContent)).toEqual([clock("2026-10-20T04:20:00Z"), clock("2026-10-20T04:21:00Z")]);
    expect(bubbleTimes[0]).toHaveAttribute("datetime", "2026-10-20T04:20:00Z");
  });

  it("puts a day separator between messages from different days only", () => {
    const { container } = renderStamped([
      msg("u1", "user", "2020-01-01T04:20:00Z"),
      msg("u2", "user", "2020-01-01T04:25:00Z"),
      msg("u3", "user", "2020-01-02T04:20:00Z"),
    ]);
    expect(container.querySelectorAll("[data-day-separator]")).toHaveLength(2);
  });
});

describe("ChatMessageList clipping containment (CHE-12453)", () => {
  it("lets the user bubble and its flex ancestors shrink so wide blocks cannot clip", async () => {
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "wide-user",
                chat_session_id: "s1",
                role: "user",
                content: "| a | b |\n|---|---|\n| 1 | 2 |",
                task_id: TASK_ID,
                created_at: new Date(0).toISOString(),
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );
    const bubble = await screen.findByTestId("chat-user-message");
    expect(bubble.className).toContain("min-w-0");
    // The list's two outer flex wrappers must be able to shrink too.
    const outer = container.firstElementChild as HTMLElement;
    expect(outer.className).toContain("min-w-0");
    expect((outer.firstElementChild as HTMLElement).className).toContain("min-w-0");
  });

  it("keeps assistant rows shrinkable and tables/code inside their own scrollers", async () => {
    const { container } = render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <QueryClientProvider client={new QueryClient()}>
          <ChatMessageList
            messages={[
              {
                id: "wide-assistant",
                chat_session_id: "s1",
                role: "assistant",
                content: "| a | b |\n|---|---|\n| 1 | 2 |\n\n```\nconst veryLongLine = 1;\n```",
                task_id: TASK_ID,
                created_at: new Date(0).toISOString(),
              },
            ]}
            pendingTask={undefined}
            availability="online"
          />
        </QueryClientProvider>
      </I18nProvider>,
    );
    const table = await screen.findByRole("table");
    // Every flex ancestor of the table up to the list root can shrink or scrolls it internally.
    let el: HTMLElement | null = table.parentElement;
    let sawShrinkable = false;
    while (el && el !== container) {
      if (el.className.includes("min-w-0")) sawShrinkable = true;
      el = el.parentElement;
    }
    expect(sawShrinkable).toBe(true);
    expect(table.closest(".tableWrapper, [class*='overflow-x']")).not.toBeNull();
    expect(container.querySelector("pre")).not.toBeNull();
  });
});
