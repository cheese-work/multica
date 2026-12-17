/**
 * @vitest-environment jsdom
 */
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi, beforeEach, afterEach } from "vitest";
import type { WSClient } from "../api/ws-client";
import { createQueryClient } from "../query-client";
import { issueKeys, type IssueSortParam } from "../issues/queries";
import type { Issue, ListIssuesCache } from "../types";
import { useRealtimeSync, type RealtimeSyncStores } from "./use-realtime-sync";
import { ingestTimeline } from "../issues/timeline-store";

vi.mock("../platform/workspace-storage", () => ({
  getCurrentWsId: () => "ws-1",
  getCurrentSlug: () => "test-ws",
  // Draft stores are now loaded transitively (storage-cleanup → register-all-drafts)
  // so their persist wiring must resolve against this mock.
  createWorkspaceAwareStorage: (adapter: unknown) => adapter,
  registerForWorkspaceRehydration: () => {},
}));

vi.mock("../paths", () => ({
  useHasOnboarded: () => true,
  resolvePostAuthDestination: () => "/",
}));

// Records every ws.on handler and onAny listener so a test can fire events directly.
function createRecordingWs(): {
  ws: WSClient;
  handlers: Record<string, (p: unknown) => void>;
  emitAny: (msg: { type: string; payload: unknown }) => void;
} {
  const handlers: Record<string, (p: unknown) => void> = {};
  const anyHandlers: Array<(msg: { type: string; payload: unknown }) => void> = [];
  const ws = {
    on: vi.fn((event: string, handler: (p: unknown) => void) => {
      handlers[event] = handler;
      return () => {};
    }),
    onAny: vi.fn((handler: (msg: { type: string; payload: unknown }) => void) => {
      anyHandlers.push(handler);
      return () => {};
    }),
    onReconnect: vi.fn(() => () => {}),
  } as unknown as WSClient;
  return {
    ws,
    handlers,
    emitAny: (msg) => {
      for (const h of anyHandlers) h(msg);
    },
  };
}

function createStores(): RealtimeSyncStores {
  return {
    authStore: Object.assign(() => ({}), {
      getState: () => ({ user: { id: "u1" } }),
      subscribe: () => () => {},
      setState: () => {},
      destroy: () => {},
    }),
  } as unknown as RealtimeSyncStores;
}

function createWrapper(qc: QueryClient) {
  return function Wrapper({ children }: { children: ReactNode }) {
    return <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
  };
}

const updatedSort: IssueSortParam = {
  sort_by: "updated_at",
  sort_direction: "desc",
};
const positionSort: IssueSortParam = { sort_by: "position" };
const updatedBoardKey = issueKeys.listSorted("ws-1", updatedSort);
const positionBoardKey = issueKeys.listSorted("ws-1", positionSort);
const lastActivityBoardKey = issueKeys.listSorted("ws-1", {
  sort_by: "last_activity",
  sort_direction: "desc",
});

function bucketed(): ListIssuesCache {
  return { byStatus: { unstarted: { issues: [], total: 1 } } };
}

describe("useRealtimeSync — comment activity cache coherence", () => {
  let qc: QueryClient;

  beforeEach(() => {
    qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  });

  afterEach(() => {
    qc.clear();
    vi.clearAllMocks();
  });

  it("coalesces a burst of comment events into one board request", async () => {
    const fetchBoard = vi.fn(async () => ({ byStatus: { unstarted: {
      issues: [{ id: "issue-1", workspace_id: "ws-1", revision: 1 } as Issue], total: 1,
    } } }));
    const { ws, handlers } = createRecordingWs();
    const hook = renderHook(() => {
      useRealtimeSync(ws, createStores());
      return useQuery({ queryKey: updatedBoardKey, queryFn: fetchBoard, staleTime: Infinity });
    }, { wrapper: createWrapper(qc) });
    await waitFor(() => expect(hook.result.current.isSuccess).toBe(true));
    fetchBoard.mockClear();
    act(() => {
      for (let i = 0; i < 20; i++) {
        handlers["comment:created"]?.({ comment: { id: `c${i}`, issue_id: "issue-1" }, issue_revision: i + 2 });
      }
    });
    await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(1));
  });

  it("coalesces a burst of issue updates for an active table", async () => {
    const key = [...issueKeys.tableAll("ws-1"), "rows", { filters: {} }];
    const fetchTable = vi.fn(async () => ({ rows: [] }));
    const { ws, handlers } = createRecordingWs();
    const hook = renderHook(() => {
      useRealtimeSync(ws, createStores());
      return useQuery({ queryKey: key, queryFn: fetchTable, staleTime: Infinity });
    }, { wrapper: createWrapper(qc) });
    await waitFor(() => expect(hook.result.current.isSuccess).toBe(true));
    fetchTable.mockClear();
    act(() => {
      for (let i = 0; i < 20; i++) handlers["issue:updated"]?.({ issue: { id: `i${i}`, title: "Changed", revision: 1 } });
    });
    await waitFor(() => expect(fetchTable).toHaveBeenCalledTimes(1));
  });

  it("coalesces issue updates for an updated-at sorted board", async () => {
    const fetchBoard = vi.fn(async () => ({ byStatus: { unstarted: {
      issues: [{ id: "issue-1", workspace_id: "ws-1", title: "Old", revision: 1 } as Issue], total: 1,
    } } }));
    const { ws, handlers } = createRecordingWs();
    const hook = renderHook(() => {
      useRealtimeSync(ws, createStores());
      return useQuery({ queryKey: updatedBoardKey, queryFn: fetchBoard, staleTime: Infinity });
    }, { wrapper: createWrapper(qc) });
    await waitFor(() => expect(hook.result.current.isSuccess).toBe(true));
    fetchBoard.mockClear();
    act(() => {
      for (let i = 0; i < 20; i++) handlers["issue:updated"]?.({ issue: { id: "issue-1", title: `Changed ${i}`, revision: i + 2 } });
    });
    await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(1));
  });

  it("runs a trailing refresh for a comment received during a slow refresh", async () => {
    let finish!: (value: ListIssuesCache) => void;
    const fetchBoard = vi.fn().mockResolvedValueOnce(bucketed())
      .mockImplementationOnce(() => new Promise<ListIssuesCache>((resolve) => { finish = resolve; }))
      .mockResolvedValue(bucketed());
    const { ws, handlers } = createRecordingWs();
    const hook = renderHook(() => {
      useRealtimeSync(ws, createStores());
      return useQuery({ queryKey: updatedBoardKey, queryFn: fetchBoard, staleTime: Infinity });
    }, { wrapper: createWrapper(qc) });
    await waitFor(() => expect(hook.result.current.isSuccess).toBe(true));
    act(() => handlers["comment:created"]?.({ comment: { id: "c1", issue_id: "i1" } }));
    await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(2));
    act(() => handlers["comment:created"]?.({ comment: { id: "c2", issue_id: "i2" } }));
    expect(fetchBoard).toHaveBeenCalledTimes(2);
    await act(async () => finish(bucketed()));
    await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(3));
  });

  it("retries a first board load that predates a comment", async () => {
    let finishFirst!: (value: ListIssuesCache) => void;
    const fetchBoard = vi.fn()
      .mockImplementationOnce(() => new Promise<ListIssuesCache>((resolve) => { finishFirst = resolve; }))
      .mockResolvedValue(bucketed());
    const { ws, handlers } = createRecordingWs();
    const hook = renderHook(() => {
      useRealtimeSync(ws, createStores());
      return useQuery({ queryKey: updatedBoardKey, queryFn: fetchBoard, staleTime: Infinity });
    }, { wrapper: createWrapper(qc) });
    await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(1));
    act(() => handlers["comment:created"]?.({ comment: { id: "c1", issue_id: "issue-1" } }));
    await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(2));
    finishFirst({ byStatus: {} });
    await waitFor(() => expect(hook.result.current.data).toEqual(bucketed()));
  });

  it("defers comment board refresh while hidden and catches up on visibility", async () => {
    qc = createQueryClient();
    const fetchBoard = vi.fn(async () => bucketed());
    const { ws, handlers } = createRecordingWs();
    const hook = renderHook(() => {
      useRealtimeSync(ws, createStores());
      return useQuery({ queryKey: updatedBoardKey, queryFn: fetchBoard, staleTime: Infinity });
    }, { wrapper: createWrapper(qc) });
    await waitFor(() => expect(hook.result.current.isSuccess).toBe(true));
    Object.defineProperty(document, "visibilityState", { configurable: true, value: "hidden" });
    try {
      act(() => handlers["comment:created"]?.({ comment: { id: "c1", issue_id: "issue-1" } }));
      await waitFor(() => expect(qc.getQueryState(updatedBoardKey)?.isInvalidated).toBe(true));
      expect(fetchBoard).toHaveBeenCalledTimes(1);
      Object.defineProperty(document, "visibilityState", { configurable: true, value: "visible" });
      document.dispatchEvent(new Event("visibilitychange"));
      await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(2));
    } finally {
      Object.defineProperty(document, "visibilityState", { configurable: true, value: "visible" });
      hook.unmount();
    }
  });

  it("defers reconnect board catch-up until a hidden tab becomes visible", async () => {
    qc = createQueryClient();
    const fetchBoard = vi.fn(async () => bucketed());
    const { ws } = createRecordingWs();
    const hook = renderHook(() => {
      useRealtimeSync(ws, createStores());
      return useQuery({ queryKey: updatedBoardKey, queryFn: fetchBoard, staleTime: Infinity });
    }, { wrapper: createWrapper(qc) });
    await waitFor(() => expect(hook.result.current.isSuccess).toBe(true));
    Object.defineProperty(document, "visibilityState", { configurable: true, value: "hidden" });
    try {
      const reconnect = vi.mocked(ws.onReconnect).mock.calls[0]?.[0];
      act(() => { for (let i = 0; i < 20; i++) reconnect?.(); });
      await waitFor(() => expect(qc.getQueryState(updatedBoardKey)?.isInvalidated).toBe(true));
      expect(fetchBoard).toHaveBeenCalledTimes(1);
      Object.defineProperty(document, "visibilityState", { configurable: true, value: "visible" });
      document.dispatchEvent(new Event("visibilitychange"));
      await waitFor(() => expect(fetchBoard).toHaveBeenCalledTimes(2));
    } finally {
      Object.defineProperty(document, "visibilityState", { configurable: true, value: "visible" });
      hook.unmount();
    }
  });

  it("invalidates the updated_at-sorted board but leaves the position board", async () => {
    qc.setQueryData<ListIssuesCache>(updatedBoardKey, bucketed());
    qc.setQueryData<ListIssuesCache>(positionBoardKey, bucketed());
    qc.setQueryData<ListIssuesCache>(lastActivityBoardKey, bucketed());
    ingestTimeline(qc, "issue-1", []);

    const { ws, handlers } = createRecordingWs();
    renderHook(() => useRealtimeSync(ws, createStores()), {
      wrapper: createWrapper(qc),
    });

    handlers["comment:created"]?.({
      comment: { id: "c1", issue_id: "issue-1" },
    });

    await waitFor(() => expect(qc.getQueryState(updatedBoardKey)?.isInvalidated).toBe(true));
    expect(qc.getQueryState(lastActivityBoardKey)?.isInvalidated).toBe(true);
    expect(qc.getQueryState(positionBoardKey)?.isInvalidated).toBe(false);
    // The per-issue timeline is still invalidated as before.
    expect(
      qc.getQueryState(issueKeys.timeline("issue-1"))?.isInvalidated,
    ).toBe(true);
  });

  it("uses update/delete owner revisions and re-sorts only last_activity", async () => {
    const detailKey = issueKeys.detail("ws-1", "issue-1");
    qc.setQueryData<Issue>(detailKey, {
      id: "issue-1",
      workspace_id: "ws-1",
      revision: 1,
    } as Issue);
    qc.setQueryData<ListIssuesCache>(updatedBoardKey, bucketed());
    qc.setQueryData<ListIssuesCache>(positionBoardKey, bucketed());
    qc.setQueryData<ListIssuesCache>(lastActivityBoardKey, bucketed());
    ingestTimeline(qc, "issue-1", []);

    const { ws, handlers } = createRecordingWs();
    renderHook(() => useRealtimeSync(ws, createStores()), {
      wrapper: createWrapper(qc),
    });

    handlers["comment:updated"]?.({
      comment: { id: "c1", issue_id: "issue-1" },
      issue_revision: 2,
    });

    await waitFor(() => expect(qc.getQueryState(detailKey)?.isInvalidated).toBe(true));
    expect(qc.getQueryState(lastActivityBoardKey)?.isInvalidated).toBe(true);
    expect(qc.getQueryState(updatedBoardKey)?.isInvalidated).toBe(false);
    expect(qc.getQueryState(positionBoardKey)?.isInvalidated).toBe(false);

    qc.setQueryData<Issue>(detailKey, {
      id: "issue-1",
      workspace_id: "ws-1",
      revision: 2,
    } as Issue);
    qc.setQueryData<ListIssuesCache>(lastActivityBoardKey, bucketed());

    handlers["comment:deleted"]?.({
      comment_id: "c1",
      issue_id: "issue-1",
      issue_revision: 3,
    });

    await waitFor(() => expect(qc.getQueryState(detailKey)?.isInvalidated).toBe(true));
    expect(qc.getQueryState(lastActivityBoardKey)?.isInvalidated).toBe(true);
  });

  it("advances a detail one revision behind from the comment event instead of refetching it", async () => {
    const detailKey = issueKeys.detail("ws-1", "issue-1");
    qc.setQueryData<Issue>(detailKey, {
      id: "issue-1",
      workspace_id: "ws-1",
      revision: 1,
      updated_at: "2026-12-01T00:00:00Z",
      last_activity_at: "2026-12-01T00:00:00Z",
    } as Issue);
    qc.setQueryData<ListIssuesCache>(updatedBoardKey, bucketed());
    qc.setQueryData<ListIssuesCache>(positionBoardKey, bucketed());
    qc.setQueryData<ListIssuesCache>(lastActivityBoardKey, bucketed());

    const { ws, handlers } = createRecordingWs();
    renderHook(() => useRealtimeSync(ws, createStores()), {
      wrapper: createWrapper(qc),
    });

    handlers["comment:created"]?.({
      comment: { id: "c1", issue_id: "issue-1" },
      issue_revision: 2,
      issue_updated_at: "2026-12-11T08:00:00Z",
      issue_last_activity_at: "2026-12-11T08:00:00.5Z",
    });

    expect(qc.getQueryData<Issue>(detailKey)).toMatchObject({
      revision: 2,
      updated_at: "2026-12-11T08:00:00Z",
      last_activity_at: "2026-12-11T08:00:00.5Z",
    });
    expect(qc.getQueryState(detailKey)?.isInvalidated).toBe(false);
    // Boards ordered by the moved timestamps still refetch to re-sort (after the batched flush).
    await waitFor(() => expect(qc.getQueryState(updatedBoardKey)?.isInvalidated).toBe(true));
    await waitFor(() => expect(qc.getQueryState(lastActivityBoardKey)?.isInvalidated).toBe(true));
    expect(qc.getQueryState(positionBoardKey)?.isInvalidated).toBe(false);

    handlers["comment:deleted"]?.({
      comment_id: "c1",
      issue_id: "issue-1",
      issue_revision: 3,
      issue_updated_at: "2026-12-11T08:00:00Z",
      issue_last_activity_at: "2026-12-11T08:01:00Z",
    });

    expect(qc.getQueryData<Issue>(detailKey)).toMatchObject({
      revision: 3,
      last_activity_at: "2026-12-11T08:01:00Z",
    });
    expect(qc.getQueryState(detailKey)?.isInvalidated).toBe(false);
  });

  it("keeps a board sorted by the moved timestamps stale so it still re-sorts", async () => {
    const issueOnBoard = {
      id: "issue-1",
      workspace_id: "ws-1",
      revision: 1,
      status: "todo",
      updated_at: "2026-12-01T00:00:00Z",
    } as Issue;
    const board = (): ListIssuesCache => ({
      byStatus: { unstarted: { issues: [issueOnBoard], total: 1 } },
    });
    qc.setQueryData<ListIssuesCache>(updatedBoardKey, board());
    qc.setQueryData<ListIssuesCache>(lastActivityBoardKey, board());
    qc.setQueryData<ListIssuesCache>(positionBoardKey, board());

    const { ws, handlers } = createRecordingWs();
    renderHook(() => useRealtimeSync(ws, createStores()), {
      wrapper: createWrapper(qc),
    });

    handlers["comment:created"]?.({
      comment: { id: "c1", issue_id: "issue-1" },
      issue_revision: 2,
      issue_updated_at: "2026-12-11T08:00:00Z",
      issue_last_activity_at: "2026-12-11T08:00:00Z",
    });

    await waitFor(() => expect(qc.getQueryState(updatedBoardKey)?.isInvalidated).toBe(true));
    await waitFor(() => expect(qc.getQueryState(lastActivityBoardKey)?.isInvalidated).toBe(true));
    // A board in any other order is advanced in place.
    expect(qc.getQueryState(positionBoardKey)?.isInvalidated).toBe(false);
    expect(
      qc.getQueryData<ListIssuesCache>(positionBoardKey)?.byStatus.unstarted?.issues[0],
    ).toMatchObject({ revision: 2, updated_at: "2026-12-11T08:00:00Z" });
  });

  it("ignores a comment event with no issue_id", () => {
    qc.setQueryData<ListIssuesCache>(updatedBoardKey, bucketed());

    const { handlers } = (() => {
      const rec = createRecordingWs();
      renderHook(() => useRealtimeSync(rec.ws, createStores()), {
        wrapper: createWrapper(qc),
      });
      return rec;
    })();

    handlers["comment:created"]?.({ comment: { id: "c1" } });

    expect(qc.getQueryState(updatedBoardKey)?.isInvalidated).toBe(false);
  });
  it("invalidates the cached comment preview on update and delete", () => {
    const previewKey = issueKeys.commentPreview("ws-1", "c1");
    qc.setQueryData(previewKey, { comment_id: "c1" });

    const { ws, handlers } = createRecordingWs();
    renderHook(() => useRealtimeSync(ws, createStores()), {
      wrapper: createWrapper(qc),
    });

    handlers["comment:updated"]?.({ comment: { id: "c1", issue_id: "issue-1" } });
    expect(qc.getQueryState(previewKey)?.isInvalidated).toBe(true);

    qc.setQueryData(previewKey, { comment_id: "c1" });
    handlers["comment:deleted"]?.({ comment_id: "c1", issue_id: "issue-1" });
    expect(qc.getQueryState(previewKey)?.isInvalidated).toBe(true);
  });

  it.each(["task:completed", "task:failed", "task:cancelled"] as const)(
    "reconciles issue timeline and detail when %s arrives even if a follow-up task event lands immediately",
    async (eventType) => {
      vi.useFakeTimers();
      try {
        const timelineKey = issueKeys.timeline("issue-1");
        const detailKey = issueKeys.detail("ws-1", "issue-1");
        const otherTimelineKey = issueKeys.timeline("issue-2");
        qc.setQueryData(timelineKey, []);
        qc.setQueryData<Issue>(detailKey, {
          id: "issue-1",
          workspace_id: "ws-1",
          revision: 1,
        } as Issue);
        qc.setQueryData(otherTimelineKey, []);

        const { ws, emitAny } = createRecordingWs();
        renderHook(() => useRealtimeSync(ws, createStores()), {
          wrapper: createWrapper(qc),
        });

        emitAny({ type: eventType, payload: { task_id: "t1", issue_id: "issue-1" } });
        // A follow-up non-terminal event on the same issue within the 100ms
        // debounce window must not cancel the terminal timeline reconcile.
        emitAny({ type: "task:queued", payload: { task_id: "t2", issue_id: "issue-1" } });

        await vi.advanceTimersByTimeAsync(150);

        expect(qc.getQueryState(timelineKey)?.isInvalidated).toBe(true);
        expect(qc.getQueryState(detailKey)?.isInvalidated).toBe(true);
        expect(qc.getQueryState(otherTimelineKey)?.isInvalidated).toBe(false);
      } finally {
        vi.useRealTimers();
      }
    },
  );

  it.each([
    { cached: 3, event: 3, refetch: false },
    { cached: 2, event: 3, refetch: true },
    // 0 is no revision, not one every cache has reached.
    { cached: 3, event: 0, refetch: true },
  ])(
    "refetches the detail on a terminal task event only when it lags the event's revision (cached $cached, event $event)",
    async ({ cached, event, refetch }) => {
      vi.useFakeTimers();
      try {
        const timelineKey = issueKeys.timeline("issue-1");
        const detailKey = issueKeys.detail("ws-1", "issue-1");
        qc.setQueryData(timelineKey, []);
        qc.setQueryData<Issue>(detailKey, {
          id: "issue-1",
          workspace_id: "ws-1",
          revision: cached,
        } as Issue);

        const { ws, emitAny } = createRecordingWs();
        renderHook(() => useRealtimeSync(ws, createStores()), {
          wrapper: createWrapper(qc),
        });

        emitAny({
          type: "task:completed",
          payload: { task_id: "t1", issue_id: "issue-1", issue_revision: event },
        });
        await vi.advanceTimersByTimeAsync(150);

        expect(qc.getQueryState(timelineKey)?.isInvalidated).toBe(true);
        expect(qc.getQueryState(detailKey)?.isInvalidated).toBe(refetch);
      } finally {
        vi.useRealTimers();
      }
    },
  );

  it("does not invalidate issue timeline on non-terminal task events", async () => {
    vi.useFakeTimers();
    try {
      const timelineKey = issueKeys.timeline("issue-1");
      qc.setQueryData(timelineKey, []);

      const { ws, emitAny } = createRecordingWs();
      renderHook(() => useRealtimeSync(ws, createStores()), {
        wrapper: createWrapper(qc),
      });

      emitAny({ type: "task:queued", payload: { task_id: "t1", issue_id: "issue-1" } });
      emitAny({ type: "task:running", payload: { task_id: "t1", issue_id: "issue-1" } });
      emitAny({ type: "task:usage", payload: { task_id: "t1", issue_id: "issue-1" } });

      await vi.advanceTimersByTimeAsync(150);

      expect(qc.getQueryState(timelineKey)?.isInvalidated).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });
});
