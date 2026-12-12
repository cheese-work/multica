"use client";

import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { chatSessionOptions } from "@multica/core/chat/queries";
import { useWorkspaceId } from "@multica/core/hooks";
import { useWorkspacePaths } from "@multica/core/paths";
import { AppLink } from "../../navigation";
import { MessageSquare } from "@multica/ui/icons";
import { ISSUE_CHIP_CLASS } from "../../issues/components/issue-chip";
import { ISSUE_CHIP_BOX_CLASS } from "../../issues/components/issue-chip-shell";

/** Leading DM glyph; same size and gap as the issue chip's status icon. */
const DM_ICON = <MessageSquare data-testid="dm-chip-icon" className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />;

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
  const { data } = useQuery(chatSessionOptions(wsId, sessionId));
  if (!data?.title) {
    // Loading or unresolvable: keep the icon. Not `.issue-mention`, so it is not counted as a resolved chip.
    return (
      <span className={ISSUE_CHIP_BOX_CLASS} data-testid="dm-chip-fallback">
        {DM_ICON}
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
      <span className={`${ISSUE_CHIP_CLASS} cursor-pointer hover:bg-accent transition-colors`}>
        {DM_ICON}
        <span className="min-w-0 truncate text-foreground">{data.title}</span>
      </span>
    </AppLink>
  );
}
