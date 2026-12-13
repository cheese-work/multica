// @vitest-environment node
import { describe, expect, it } from "vitest";
import type { ChatMessage, ChatSession } from "@multica/core/types";
import { boundaryMayBeOlder, entryLastReadAt, firstUnreadMessageId } from "./last-read";

const msg = (id: string, role: "user" | "assistant", createdAt: string, kind?: string) =>
  ({ id, role, created_at: createdAt, message_kind: kind, content: "", chat_session_id: "s", task_id: null }) as ChatMessage;

describe("entryLastReadAt", () => {
  it("returns the cursor only for a session with unread replies", () => {
    expect(entryLastReadAt({ has_unread: true, last_read_at: "2026-01-01T00:00:00Z" } as ChatSession)).toBe("2026-01-01T00:00:00Z");
    expect(entryLastReadAt({ has_unread: false, last_read_at: "2026-01-01T00:00:00Z" } as ChatSession)).toBeNull();
    expect(entryLastReadAt({ has_unread: true, last_read_at: null } as ChatSession)).toBeNull();
    expect(entryLastReadAt({ has_unread: true } as ChatSession)).toBeNull();
    expect(entryLastReadAt(undefined)).toBeNull();
  });
});

describe("firstUnreadMessageId", () => {
  const messages = [
    msg("a1", "assistant", "2026-01-01T00:00:00Z"),
    msg("u1", "user", "2026-01-01T00:01:00Z"),
    msg("a2", "assistant", "2026-01-01T00:02:00Z"),
    msg("a3", "assistant", "2026-01-01T00:03:00Z"),
  ];

  it("picks the earliest assistant message after the cursor", () => {
    expect(firstUnreadMessageId(messages, "2026-01-01T00:01:30Z")).toBe("a2");
  });

  it("skips user messages that are newer than the cursor", () => {
    expect(firstUnreadMessageId(messages, "2026-01-01T00:00:30Z")).toBe("a2");
  });

  it("counts a message in the same second as the cursor (mark-unread leaves it 1µs earlier)", () => {
    expect(firstUnreadMessageId(messages, "2026-01-01T00:02:00Z")).toBe("a2");
  });

  it("skips decision lifecycle rows like the server unread count", () => {
    const list = [
      msg("a1", "assistant", "2026-01-01T00:00:00Z"),
      msg("n1", "assistant", "2026-01-01T00:02:00Z", "decision_cancel_notice"),
      msg("n2", "assistant", "2026-01-01T00:02:30Z", "decision_reference"),
      msg("a2", "assistant", "2026-01-01T00:03:00Z"),
    ];
    expect(firstUnreadMessageId(list, "2026-01-01T00:01:00Z")).toBe("a2");
  });

  it("returns null with no cursor, an invalid cursor, or nothing after it", () => {
    expect(firstUnreadMessageId(messages, null)).toBeNull();
    expect(firstUnreadMessageId(messages, "not a date")).toBeNull();
    expect(firstUnreadMessageId(messages, "2026-01-02T00:00:00Z")).toBeNull();
  });
});

describe("boundaryMayBeOlder", () => {
  it("is true while the oldest loaded message is already unread", () => {
    const list = [msg("a1", "assistant", "2026-01-01T00:02:00Z")];
    expect(boundaryMayBeOlder(list, "2026-01-01T00:01:00Z")).toBe(true);
    expect(boundaryMayBeOlder(list, "2026-01-01T00:03:00Z")).toBe(false);
    expect(boundaryMayBeOlder([], "2026-01-01T00:01:00Z")).toBe(false);
    expect(boundaryMayBeOlder(list, null)).toBe(false);
  });
});
