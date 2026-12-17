import { isDecisionLifecycleMessage } from "@multica/core/chat/unread";
import type { ChatMessage, ChatSession } from "@multica/core/types";

/**
 * The read cursor to show as a "last read" divider for a DM that is being
 * opened: the session's `last_read_at` when it has unread replies, else null.
 * Captured on entry, because the auto mark-read moves the cursor right after.
 */
export function entryLastReadAt(session: ChatSession | null | undefined): string | null {
  return session?.has_unread && session.last_read_at ? session.last_read_at : null;
}

/**
 * The first unread reply: the earliest assistant message at or after the
 * cursor, skipping the decision lifecycle rows the server's `unread_count`
 * also skips. `messages` are oldest first.
 *
 * Message times and the cursor both arrive at second precision, and the
 * cursor can sit a microsecond before the message it marks unread, so the two
 * are compared by whole second with `>=`. A reply that landed in the same
 * second as a mark-read can show as unread; the other way round the divider
 * would hide a reply that is unread.
 */
export function firstUnreadMessageId(
  messages: readonly ChatMessage[],
  lastReadAt: string | null | undefined,
): string | null {
  if (!lastReadAt) return null;
  const cursor = Date.parse(lastReadAt);
  if (Number.isNaN(cursor)) return null;
  for (const m of messages) {
    if (m.role !== "assistant" || isDecisionLifecycleMessage(m.message_kind)) continue;
    const at = Date.parse(m.created_at);
    if (!Number.isNaN(at) && at >= cursor) return m.id;
  }
  return null;
}

/** True when the oldest loaded message is already unread, so the boundary may sit on an older page. */
export function boundaryMayBeOlder(
  messages: readonly ChatMessage[],
  lastReadAt: string | null | undefined,
): boolean {
  const oldest = messages[0];
  if (!lastReadAt || !oldest) return false;
  const cursor = Date.parse(lastReadAt);
  const at = Date.parse(oldest.created_at);
  return !Number.isNaN(cursor) && !Number.isNaN(at) && at >= cursor;
}
