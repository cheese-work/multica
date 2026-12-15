"use client";

import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { chatSessionOptions } from "@multica/core/chat/queries";
import { useWorkspaceId } from "@multica/core/hooks";
import { useWorkspacePaths } from "@multica/core/paths";
import { AppLink } from "../../navigation";
import { ISSUE_CHIP_CLASS } from "../../issues/components/issue-chip";

// Fixed width, as the comment chip: the pending box and the resolved chip lay out alike.
const chatChipClass = () => `${ISSUE_CHIP_CLASS} w-[min(18rem,100%)]`;

/**
 * Navigable chip for a DM link: the DM title, opening that DM (and message)
 * in-app. While the title resolves, or when the server will not resolve it
 * (deleted, no access), `fallback` renders instead, so the link never vanishes.
 */
export function ChatSessionMentionCard({
  sessionId,
  messageId,
  fallback,
}: {
  sessionId: string;
  messageId?: string | null;
  fallback: ReactNode;
}) {
  const wsId = useWorkspaceId();
  const p = useWorkspacePaths();
  const { data, isPending } = useQuery(chatSessionOptions(wsId, sessionId));
  // While the title resolves the chip's fixed-width box holds the line layout
  // (the raw URL would wrap to several lines); a miss keeps the link.
  if (!data?.title) {
    if (!isPending) return <>{fallback}</>;
    return (
      <span className={`${chatChipClass()} border-transparent`} aria-busy="true">
        <span className="min-w-0 truncate">{fallback}</span>
      </span>
    );
  }

  const message = messageId ? `&message=${encodeURIComponent(messageId)}` : "";
  return (
    <AppLink
      href={`${p.chat()}?session=${encodeURIComponent(sessionId)}${message}`}
      newTabTitle={data.title}
      className="issue-mention align-middle"
    >
      <span className={`${chatChipClass()} cursor-pointer hover:bg-accent transition-colors`}>
        <span className="min-w-0 truncate text-foreground">{data.title}</span>
      </span>
    </AppLink>
  );
}
