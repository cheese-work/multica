import {
  InfiniteQueryObserver,
  QueryClient,
  QueryObserver,
  type InfiniteData,
} from "@tanstack/react-query";
import { describe, expect, it } from "vitest";
import { chatKeys } from "./queries";
import {
  ingestChatMessagesPage,
  selectChatMessagePageRows,
  patchChatMessageInCaches,
  upsertChatMessageToCaches,
  type ChatMessageIds,
} from "./message-cache";
import type { EntityTable } from "../normalized/entity-table";
import type { ChatMessage, ChatMessagesPage } from "../types";

const sessionId = "session-1";
const flatKey = chatKeys.messages(sessionId);
const pageKey = chatKeys.messagesPage(sessionId);

function qcWith(messages: ChatMessage[] | null, pages?: ChatMessagesPage[]) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  if (messages) qc.setQueryData<ChatMessage[]>(flatKey, messages);
  if (pages) {
    qc.setQueryData<InfiniteData<ChatMessagesPage>>(pageKey, {
      pages,
      pageParams: pages.map((_, i) => (i === 0 ? null : { created_at: "x", id: "x" })),
    });
  }
  return qc;
}

function message(overrides: Partial<ChatMessage> = {}): ChatMessage {
  return {
    id: "msg-1",
    chat_session_id: sessionId,
    role: "user",
    content: "hello",
    task_id: "task-1",
    created_at: "2026-05-13T05:00:00Z",
    ...overrides,
  };
}

function page(messages: ChatMessage[]): ChatMessagesPage {
  return { messages, limit: 50, has_more: false, next_cursor: null };
}

function flatIds(qc: QueryClient) {
  return qc.getQueryData<ChatMessage[]>(flatKey)?.map((m) => m.id);
}

/** Row ids per page as a reader resolves them: from the store, in the page order of the query. */
function pageIds(qc: QueryClient) {
  const params = qc.getQueryData<InfiniteData<ChatMessagesPage>>(pageKey)?.pageParams;
  if (!params) return undefined;
  return selectChatMessagePageRows(
    qc.getQueryData<EntityTable<ChatMessage>>(chatKeys.messageEntities()),
    qc.getQueryData<ChatMessageIds>(chatKeys.messageIds(sessionId)),
    params,
  ).map((rows) => rows.map((m) => m.id));
}

describe("upsertChatMessageToCaches", () => {
  it("keeps an inactive invalidated page stale through a message and a patch, then heals on mount", async () => {
    const old = message({ id: "old" });
    const missed = message({ id: "missed" });
    const latest = message({ id: "latest" });
    const qc = qcWith([old], [page([old])]);
    await qc.invalidateQueries({ queryKey: flatKey, refetchType: "none" });
    await qc.invalidateQueries({ queryKey: pageKey, refetchType: "none" });
    upsertChatMessageToCaches(qc, sessionId, latest);
    patchChatMessageInCaches(qc, sessionId, latest.id, (m) => ({ ...m, elapsed_ms: 1 }));
    expect(qc.getQueryState(flatKey)?.isInvalidated).toBe(true);
    expect(qc.getQueryState(pageKey)?.isInvalidated).toBe(true);
    expect(pageIds(qc)).not.toEqual([["old", "latest"]]);
    const observer = new InfiniteQueryObserver(qc, {
      queryKey: pageKey, initialPageParam: null, staleTime: Infinity,
      queryFn: ({ signal }) => Promise.resolve(ingestChatMessagesPage(qc, sessionId, null, page([old, missed, latest]), signal)),
      getNextPageParam: () => undefined,
    });
    const unsubscribe = observer.subscribe(() => undefined);
    await observer.refetch();
    expect(pageIds(qc)).toEqual([["old", "missed", "latest"]]);
    unsubscribe();
  });

  it.each([
    { first: ["m4", "m5"], second: ["m2", "m3"] },
    { first: ["m9", "m10"], second: ["m7", "m8"] },
  ])("keeps loaded pages visible while rebuilding cursor windows: $first", async ({ first, second }) => {
    const rows = (names: string[]) => names.map((id) => message({ id }));
    const oldCursor = { created_at: "x", id: "x" };
    const newCursor = { created_at: "x", id: first[0]! };
    const qc = qcWith(null, [
      { ...page(rows(["m3", "m4"])), has_more: true, next_cursor: oldCursor },
      page(rows(["m1", "m2"])),
    ]);
    let releaseSecond!: () => void;
    let startedSecond!: () => void;
    const secondStarted = new Promise<void>((resolve) => { startedSecond = resolve; });
    const secondReady = new Promise<void>((resolve) => { releaseSecond = resolve; });
    const notifications: number[] = [];
    const observer = new InfiniteQueryObserver(qc, {
      queryKey: pageKey,
      initialPageParam: null as typeof newCursor | null,
      staleTime: Infinity,
      queryFn: async ({ pageParam, signal }) => {
        if (pageParam) {
          startedSecond();
          await secondReady;
          return ingestChatMessagesPage(qc, sessionId, pageParam, page(rows(second)), signal);
        }
        return ingestChatMessagesPage(qc, sessionId, null, {
          ...page(rows(first)), has_more: true, next_cursor: newCursor,
        }, signal);
      },
      getNextPageParam: (lastPage) => lastPage.has_more ? lastPage.next_cursor ?? undefined : undefined,
    });
    const unsubscribe = observer.subscribe((result) => {
      if (result.data) notifications.push(result.data.pages.length);
    });
    const refetch = observer.refetch();
    await secondStarted;
    releaseSecond();
    await refetch;
    expect(notifications).not.toContain(1);
    expect(pageIds(qc)).toEqual([first, second]);
    expect(qc.getQueryData<InfiniteData<ChatMessagesPage>>(pageKey)?.pageParams).toEqual([null, newCursor]);
    unsubscribe();
  });

  it("leaves both caches invalidated after cancelling an inactive prefetch", async () => {
    const old = message({ id: "old" });
    const qc = qcWith([old], [page([old])]);
    const fetching = qc.prefetchInfiniteQuery({
      queryKey: pageKey, initialPageParam: null, staleTime: 0,
      queryFn: () => new Promise<ChatMessagesPage>(() => {}),
      getNextPageParam: () => undefined,
    });
    expect(qc.getQueryState(pageKey)?.fetchStatus).toBe("fetching");
    upsertChatMessageToCaches(qc, sessionId, message({ id: "latest" }));
    await fetching;
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(qc.getQueryState(flatKey)?.isInvalidated).toBe(true);
    expect(qc.getQueryState(pageKey)?.isInvalidated).toBe(true);
    expect(pageIds(qc)).toEqual([["old"]]);
  });

  it("seeds the first page when a new session's flat query is fetching", async () => {
    const qc = qcWith(null);
    const fetching = qc.prefetchQuery({
      queryKey: flatKey,
      queryFn: () => new Promise<ChatMessage[]>(() => {}),
    });
    upsertChatMessageToCaches(qc, sessionId, message(), { seedIfMissing: true });
    await fetching;
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(pageIds(qc)).toEqual([["msg-1"]]);
    expect(qc.getQueryState(pageKey)?.isInvalidated).toBe(true);
  });
  it("writes into both caches in one call", () => {
    const existing = message({ id: "msg-0" });
    const qc = qcWith([existing], [page([existing])]);

    upsertChatMessageToCaches(qc, sessionId, message());

    expect(flatIds(qc)).toEqual(["msg-0", "msg-1"]);
    expect(pageIds(qc)).toEqual([["msg-0", "msg-1"]]);
  });

  it("appends to the newest page only, never to older pages", () => {
    const older = message({ id: "msg-old", created_at: "2026-05-13T04:00:00Z" });
    const latest = message({ id: "msg-latest" });
    // Page 0 is the newest window; later pages are older cursor pages.
    const qc = qcWith(null, [page([latest]), page([older])]);

    upsertChatMessageToCaches(qc, sessionId, message({ id: "msg-new" }));
    upsertChatMessageToCaches(qc, sessionId, message({ id: "msg-new" }));

    expect(pageIds(qc)).toEqual([["msg-latest", "msg-new"], ["msg-old"]]);
  });

  it("merges a repeat instead of appending, wherever the row lives", () => {
    const inOlderPage = message({ id: "msg-old" });
    const qc = qcWith([inOlderPage], [page([]), page([inOlderPage])]);

    upsertChatMessageToCaches(qc, sessionId, message({ id: "msg-old", elapsed_ms: 42 }));

    expect(pageIds(qc)).toEqual([[], ["msg-old"]]);
    expect(
      qc.getQueryData<EntityTable<ChatMessage>>(chatKeys.messageEntities())?.byId["msg-old"]
        ?.elapsed_ms,
    ).toBe(42);
  });

  // The reason the merge direction matters: the send response carries draft
  // attachments, the chat:message echo of the same send has no attachments
  // field at all. Whichever lands first, the attachments must survive.
  it("keeps the richer row regardless of arrival order", () => {
    const withAttachments = message({ attachments: [{ id: "att-1" } as never] });
    const fromWs = message();

    const sendFirst = qcWith([withAttachments], [page([withAttachments])]);
    upsertChatMessageToCaches(sendFirst, sessionId, fromWs);
    expect(sendFirst.getQueryData<ChatMessage[]>(flatKey)?.[0]?.attachments).toHaveLength(1);

    const wsFirst = qcWith([fromWs], [page([fromWs])]);
    upsertChatMessageToCaches(wsFirst, sessionId, withAttachments);
    expect(wsFirst.getQueryData<ChatMessage[]>(flatKey)?.[0]?.attachments).toHaveLength(1);
  });

  it("keeps the row reference stable when nothing was filled", () => {
    const existing = message({ elapsed_ms: 7 });
    const qc = qcWith([existing], [page([existing])]);

    upsertChatMessageToCaches(qc, sessionId, message({ elapsed_ms: 999, content: "x" }));

    expect(qc.getQueryData<ChatMessage[]>(flatKey)?.[0]).toBe(existing);
  });

  it("keeps a WebSocket upsert when older message fetches resolve afterward", async () => {
    const old = message({ id: "msg-old" });
    const incoming = message({ id: "msg-new" });
    const missed = message({ id: "msg-missed" });
    const qc = qcWith([old], [page([old])]);
    let resolveFlat!: (messages: ChatMessage[]) => void;
    let resolvePage!: (page: ChatMessagesPage) => void;
    let flatCalls = 0;
    let pageCalls = 0;
    const flatObserver = new QueryObserver(qc, {
      queryKey: flatKey,
      queryFn: () => flatCalls++ === 0
        ? new Promise<ChatMessage[]>((resolve) => { resolveFlat = resolve; })
        : Promise.resolve([old, missed, incoming]),
      staleTime: Infinity,
    });
    const pageObserver = new InfiniteQueryObserver(qc, {
      queryKey: pageKey,
      initialPageParam: null,
      // Like the real query function: every fetched page goes through the message door.
      queryFn: async ({ client, pageParam, signal }) =>
        ingestChatMessagesPage(
          client,
          sessionId,
          pageParam,
          await (pageCalls++ === 0
            ? new Promise<ChatMessagesPage>((resolve) => { resolvePage = resolve; })
            : Promise.resolve(page([old, missed, incoming]))),
          signal,
        ),
      getNextPageParam: () => undefined,
      staleTime: Infinity,
    });
    const unsubscribeFlat = flatObserver.subscribe(() => undefined);
    const unsubscribePage = pageObserver.subscribe(() => undefined);
    const flatFetch = flatObserver.refetch();
    const pageFetch = pageObserver.refetch();

    expect(qc.getQueryState(flatKey)?.fetchStatus).toBe("fetching");
    expect(qc.getQueryState(pageKey)?.fetchStatus).toBe("fetching");
    upsertChatMessageToCaches(qc, sessionId, incoming);
    resolveFlat([old, missed]);
    resolvePage(page([old, missed]));
    await Promise.all([flatFetch, pageFetch]);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(flatCalls).toBe(2);
    expect(pageCalls).toBe(2);

    expect(flatIds(qc)).toEqual(["msg-old", "msg-missed", "msg-new"]);
    expect(pageIds(qc)).toEqual([["msg-old", "msg-missed", "msg-new"]]);
    unsubscribeFlat();
    unsubscribePage();
  });

  it("leaves an unfetched cache alone by default", () => {
    const qc = qcWith(null);

    upsertChatMessageToCaches(qc, sessionId, message());

    expect(qc.getQueryData(flatKey)).toBeUndefined();
    expect(qc.getQueryData(pageKey)).toBeUndefined();
  });

  it("seeds both caches for a brand-new session when asked", () => {
    const qc = qcWith(null);

    upsertChatMessageToCaches(qc, sessionId, message(), { seedIfMissing: true });

    expect(flatIds(qc)).toEqual(["msg-1"]);
    expect(pageIds(qc)).toEqual([["msg-1"]]);
    const seeded = qc.getQueryData<InfiniteData<ChatMessagesPage>>(pageKey);
    expect(seeded?.pages[0]?.has_more).toBe(false);
    expect(seeded?.pageParams).toEqual([null]);
  });

  it("does not seed twice when the same send is applied again", () => {
    const qc = qcWith(null);

    upsertChatMessageToCaches(qc, sessionId, message(), { seedIfMissing: true });
    upsertChatMessageToCaches(qc, sessionId, message(), { seedIfMissing: true });

    expect(flatIds(qc)).toEqual(["msg-1"]);
    expect(pageIds(qc)).toEqual([["msg-1"]]);
  });
});
