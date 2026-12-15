import type { ChatMessage } from "@multica/core/types";

/**
 * The server persists each sealed text block of a running turn as its own
 * assistant row with no task_id (chatInterimMessageID, server/internal/service/task.go):
 * the block's start seq leads the id and the version nibble is 8. The task
 * timeline still holds the same block, so the list reads the seqs here and
 * lets the persisted row own the text. Matching on seq, never on text, keeps
 * separate notes that happen to read the same.
 */
const INTERIM_ID = /^([0-9a-f]{8})-[0-9a-f]{4}-8[0-9a-f]{3}-/i;

function interimSeq(m: ChatMessage): number | null {
  if (m.role !== "assistant" || m.task_id) return null;
  const hit = INTERIM_ID.exec(m.id);
  return hit ? parseInt(hit[1]!, 16) : null;
}

/**
 * Seqs of the interim rows directly above `end` (exclusive) in `messages`.
 * Only the contiguous run counts: an earlier turn's rows can share a seq.
 */
export function interimSeqsBefore(messages: readonly ChatMessage[], end: number): ReadonlySet<number> | undefined {
  let seqs: Set<number> | undefined;
  for (let i = end - 1; i >= 0; i--) {
    const seq = interimSeq(messages[i]!);
    if (seq === null) break;
    (seqs ??= new Set()).add(seq);
  }
  return seqs;
}
