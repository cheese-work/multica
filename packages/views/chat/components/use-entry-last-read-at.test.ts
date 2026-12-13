import { describe, expect, it } from "vitest";
import { renderHook } from "@testing-library/react";
import type { ChatSession } from "@multica/core/types";
import { useEntryLastReadAt } from "./use-entry-last-read-at";

const session = (id: string, over: Partial<ChatSession> = {}) =>
  ({ id, has_unread: false, last_read_at: "2026-01-01T00:00:00Z", ...over }) as ChatSession;

describe("useEntryLastReadAt", () => {
  it("keeps the cursor captured on entry after the auto mark-read clears the unread state", () => {
    const { result, rerender } = renderHook(
      ({ id, s }: { id: string; s: ChatSession }) => useEntryLastReadAt(id, s),
      { initialProps: { id: "a", s: session("a", { has_unread: true }) } },
    );
    expect(result.current).toBe("2026-01-01T00:00:00Z");
    // markRead: unread cleared, cursor moved.
    rerender({ id: "a", s: session("a", { has_unread: false, last_read_at: "2026-01-05T00:00:00Z" }) });
    expect(result.current).toBe("2026-01-01T00:00:00Z");
  });

  it("is null for a DM opened with nothing unread, and stays null when a reply lands while reading", () => {
    const { result, rerender } = renderHook(
      ({ id, s }: { id: string; s: ChatSession }) => useEntryLastReadAt(id, s),
      { initialProps: { id: "a", s: session("a") } },
    );
    expect(result.current).toBeNull();
    rerender({ id: "a", s: session("a", { has_unread: true }) });
    expect(result.current).toBeNull();
  });

  it("waits for the session row, then captures it once", () => {
    const { result, rerender } = renderHook(
      ({ id, s }: { id: string; s: ChatSession | undefined }) => useEntryLastReadAt(id, s),
      { initialProps: { id: "a", s: undefined as ChatSession | undefined } },
    );
    expect(result.current).toBeNull();
    rerender({ id: "a", s: session("a", { has_unread: true }) });
    expect(result.current).toBe("2026-01-01T00:00:00Z");
  });

  it("drops the cursor on a switch, and never shows the previous session's cursor", () => {
    const { result, rerender } = renderHook(
      ({ id, s }: { id: string; s: ChatSession }) => useEntryLastReadAt(id, s),
      { initialProps: { id: "a", s: session("a", { has_unread: true }) } },
    );
    rerender({ id: "b", s: session("a", { has_unread: true }) });
    expect(result.current).toBeNull();
    rerender({ id: "b", s: session("b", { has_unread: true, last_read_at: "2026-02-01T00:00:00Z" }) });
    expect(result.current).toBe("2026-02-01T00:00:00Z");
    // Back to a, which has been read by now.
    rerender({ id: "a", s: session("a", { has_unread: false }) });
    expect(result.current).toBeNull();
  });
});
