import { describe, expect, it, vi } from "vitest";
import { act, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import { chatKeys } from "@multica/core/chat/queries";
import type { ChatMessage, TaskMessagePayload } from "@multica/core/types";
import type { ReactElement } from "react";
import enChat from "../../locales/en/chat.json";

// Real react-virtuoso renders no data rows under jsdom's zero-height viewport.
vi.mock("react-virtuoso", () => ({
  Virtuoso: ({
    data,
    itemContent,
    computeItemKey,
  }: {
    data: unknown[];
    itemContent: (i: number, item: unknown) => ReactElement;
    computeItemKey: (i: number, item: unknown) => string;
  }) => (
    <div>
      {data.map((item, i) => (
        <div key={computeItemKey(i, item)}>{itemContent(i, item)}</div>
      ))}
    </div>
  ),
}));
vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => <span /> }));
vi.mock("@multica/core/workspace/hooks", () => ({ useActorName: () => ({ getActorName: () => "Terra" }) }));

import { ChatMessageList } from "./chat-message-list";

const TASK_ID = "6af44cbe-80ab-4dfe-b07d-bd3cfd588f4d";
const SESSION_ID = "22222222-2222-4222-8222-222222222222";
const NOTE_A = "Synthetic note A: checking the fixtures.";
const NOTE_B = "Synthetic note B: running the suite.";
const NOTE_C = "Synthetic note C: reading the output.";

// Same layout as the server's chatInterimMessageID: the block's start seq
// leads the id and the version nibble is 8.
function interimId(seq: number, salt = "0"): string {
  const head = seq.toString(16).padStart(8, "0");
  return `${head}-0000-8000-8000-00000000000${salt}`;
}

function interim(seq: number, content: string, createdAt = "2026-12-14T02:26:01Z"): ChatMessage {
  return {
    id: interimId(seq),
    chat_session_id: SESSION_ID,
    role: "assistant",
    content,
    task_id: null,
    created_at: createdAt,
  } as ChatMessage;
}

function user(content: string): ChatMessage {
  return {
    id: "11111111-1111-4111-8111-111111111111",
    chat_session_id: SESSION_ID,
    role: "user",
    content,
    task_id: null,
    created_at: "2026-12-14T02:25:00Z",
  } as ChatMessage;
}

function final(content: string): ChatMessage {
  return {
    id: "01a2726c-0000-7000-8000-000000000001",
    chat_session_id: SESSION_ID,
    role: "assistant",
    content,
    task_id: TASK_ID,
    created_at: "2026-12-14T02:31:00Z",
  } as ChatMessage;
}

function tm(seq: number, type: TaskMessagePayload["type"], extra: Partial<TaskMessagePayload> = {}) {
  return { task_id: TASK_ID, seq, type, ...extra } as TaskMessagePayload;
}

// text(0) tool(1,2) text(3) tool(4,5) text(6, still open: not persisted yet)
const TIMELINE: TaskMessagePayload[] = [
  tm(0, "text", { content: NOTE_A }),
  tm(1, "tool_use", { tool: "Bash", input: { command: "ls" } }),
  tm(2, "tool_result", { tool: "Bash", output: "ok" }),
  tm(3, "text", { content: NOTE_B }),
  tm(4, "tool_use", { tool: "Bash", input: { command: "pwd" } }),
  tm(5, "tool_result", { tool: "Bash", output: "ok" }),
];

function view(qc: QueryClient, messages: ChatMessage[], pending: boolean) {
  return (
    <I18nProvider locale="en" resources={{ en: { chat: enChat } }}>
      <QueryClientProvider client={qc}>
        <ChatMessageList
          messages={messages}
          pendingTask={pending ? { task_id: TASK_ID, status: "running" } : null}
          availability="online"
        />
      </QueryClientProvider>
    </I18nProvider>
  );
}

function client(timeline: TaskMessagePayload[]) {
  const qc = new QueryClient();
  qc.setQueryData(chatKeys.taskMessages(TASK_ID), timeline);
  return qc;
}

const count = (text: string) => screen.queryAllByText(text).length;

describe("ChatMessageList persisted interim rows vs the task timeline", () => {
  it("renders each persisted progress note once while the live timeline runs", async () => {
    const qc = client(TIMELINE);
    render(view(qc, [user("go"), interim(0, NOTE_A), interim(3, NOTE_B)], true));
    await screen.findByText("4 steps");
    // The folded middle is collapsed, so the DOM holds the persisted rows plus
    // whatever the live panel lifts above or below the fold.
    expect(count(NOTE_A)).toBe(1);
    expect(count(NOTE_B)).toBe(1);
  });

  it("keeps two separate notes with identical text when their seqs differ", async () => {
    const qc = client([
      tm(0, "text", { content: NOTE_A }),
      tm(1, "tool_use", { tool: "Bash", input: { command: "ls" } }),
      tm(2, "text", { content: NOTE_A }),
      tm(3, "tool_use", { tool: "Bash", input: { command: "pwd" } }),
    ]);
    render(view(qc, [user("go"), interim(0, NOTE_A), interim(2, NOTE_A)], true));
    await screen.findByText("2 steps");
    expect(count(NOTE_A)).toBe(2);
  });

  it("does not hide a timeline note that is not persisted yet", async () => {
    const qc = client([...TIMELINE, tm(6, "text", { content: "Unsealed note C." })]);
    render(view(qc, [user("go"), interim(0, NOTE_A), interim(3, NOTE_B)], true));
    await screen.findByText("Unsealed note C.");
    expect(count(NOTE_A)).toBe(1);
    expect(count(NOTE_B)).toBe(1);
  });

  it("ignores interim rows of an earlier turn that happen to share a seq", async () => {
    const qc = client(TIMELINE);
    const older = [interim(0, "Older turn note.", "2026-12-13T02:00:00Z")];
    render(view(qc, [...older, user("again"), interim(3, NOTE_B)], true));
    await screen.findByText("4 steps");
    expect(count("Older turn note.")).toBe(1);
    expect(count(NOTE_B)).toBe(1);
    // Seq 0 of this turn is not persisted, so the live panel still shows it.
    expect(count(NOTE_A)).toBe(1);
  });

  it("renders each note once after completion and on reload", async () => {
    const qc = client(TIMELINE);
    const messages = [user("go"), interim(0, NOTE_A), interim(3, NOTE_B), final("All done.")];
    const { rerender } = render(view(qc, messages.slice(0, 3), true));
    await screen.findByText("4 steps");
    rerender(view(qc, messages, false));
    expect(count(NOTE_A)).toBe(1);
    expect(count(NOTE_B)).toBe(1);
    expect(count("All done.")).toBe(1);

  });

  it("renders each note once after a reconnect replay and keeps tool details", async () => {
    const qc = client(TIMELINE);
    const persisted = [user("go"), interim(0, NOTE_A), interim(3, NOTE_B)];
    const { rerender } = render(view(qc, persisted, true));
    await screen.findByText("4 steps");

    // Reconnect: the task messages are refetched as fresh objects with the
    // same seqs, and the chat history is replaced by a fresh array, with a
    // note sealed while the socket was down.
    act(() => {
      qc.setQueryData(chatKeys.taskMessages(TASK_ID), [
        ...TIMELINE.map((m) => ({ ...m })),
        tm(6, "text", { content: NOTE_C }),
        tm(7, "tool_use", { tool: "Bash", input: { command: "date" } }),
      ]);
    });
    rerender(view(qc, [...persisted.map((m) => ({ ...m })), interim(6, NOTE_C)], true));
    await screen.findByText("5 steps");
    expect(count(NOTE_A)).toBe(1);
    expect(count(NOTE_B)).toBe(1);
    expect(count(NOTE_C)).toBe(1);

    // Tool details stay in the fold and are not touched by the filter.
    act(() => {
      screen.getByText("5 steps").click();
    });
    expect(count("Bash result: ok")).toBe(2);
    expect(count(NOTE_A) + count(NOTE_B) + count(NOTE_C)).toBe(3);
  });

  it("renders each note once on a fresh mount of the settled turn (reload)", () => {
    const messages = [user("go"), interim(0, NOTE_A), interim(3, NOTE_B), final("All done.")];
    render(view(client(TIMELINE), messages, false));
    expect(count(NOTE_A)).toBe(1);
    expect(count(NOTE_B)).toBe(1);
  });

  it("leaves a tool-only run untouched", async () => {
    const qc = client(TIMELINE.slice(1, 3));
    render(view(qc, [user("go")], true));
    await screen.findByText("2 steps");
    expect(count(NOTE_A)).toBe(0);
  });
});
