"use client";

import { useState } from "react";
import type { ChatSession } from "@multica/core/types";
import { entryLastReadAt } from "../lib/last-read";

/**
 * The read cursor as the DM was opened, or null when it had no unread replies.
 *
 * The auto mark-read moves the cursor a tick after the open, so it is captured
 * once per session, the first time that session's row is known, and held while
 * the session stays open. A reply that arrives while the reader is already
 * here is read at once and never opens a "last read" divider. Switching to
 * another session and back captures again, from a session that is by then read.
 */
export function useEntryLastReadAt(
  sessionId: string | null,
  session: ChatSession | null | undefined,
): string | null {
  const [entry, setEntry] = useState<{
    sessionId: string | null;
    resolved: boolean;
    lastReadAt: string | null;
  }>({ sessionId, resolved: false, lastReadAt: null });
  // Adjusted while rendering, like a derived reset, so the new session never
  // renders a frame with the previous session's cursor.
  if (entry.sessionId !== sessionId) {
    setEntry({ sessionId, resolved: false, lastReadAt: null });
  } else if (!entry.resolved && sessionId && session?.id === sessionId) {
    setEntry({ sessionId, resolved: true, lastReadAt: entryLastReadAt(session) });
  }
  return entry.sessionId === sessionId ? entry.lastReadAt : null;
}
