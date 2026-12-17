"use client";

import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { AnimatePresence, motion, useIsPresent } from "motion/react";
import { toast } from "sonner";
import { useQuery } from "@tanstack/react-query";
import { Virtuoso, type Components, type VirtuosoHandle } from "react-virtuoso";
import { cn } from "@multica/ui/lib/utils";
import { Skeleton } from "@multica/ui/components/ui/skeleton";
import { Button } from "@multica/ui/components/ui/button";
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from "@multica/ui/components/ui/collapsible";
import {
  Tooltip,
  TooltipTrigger,
  TooltipContent,
} from "@multica/ui/components/ui/tooltip";
import {
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
} from "@multica/ui/components/ui/hover-card";
import {
  ChevronRight,
  ChevronDown,
  Brain,
  AlertCircle,
  AlertTriangle,
  ArrowUp,
  ArrowUpRight,
  FileText,
  Pencil,
  RotateCw,
  Search,
  Terminal,
  Wrench,
} from "@multica/ui/icons";
import { NumberFlow } from "@multica/ui/components/ui/number-flow";
import { UI_EASE_IN, UI_EASE_OUT, UI_MOTION_DURATION } from "@multica/ui/lib/motion";
import { CopyCheckIcon } from "@multica/ui/components/common/copy-check-icon";
import { TruncatedTooltip } from "@multica/ui/components/common/truncated-tooltip";
import { useScrollFade } from "@multica/ui/hooks/use-scroll-fade";
import { prefersReducedMotion, useReducedMotion } from "@multica/core/appearance";
import { isTaskMessageTaskId, taskMessagesOptions } from "@multica/core/chat/queries";
import { RichContent } from "../../rich-content";
import { MediaSourceProvider } from "../../media/media-context";
import { RichContentScrollRootProvider } from "../../rich-content/scroll-root";
import { NextSelfMention, useMentionsViewer } from "../../rich-content/next-self-mention";
import { copyText } from "@multica/ui/lib/clipboard";
import { AttachmentList } from "../../issues/components/attachment-list";
import { PreviewSequenceProvider, collectPreviewSequence } from "../../editor/preview-sequence-context";
import type { AgentAvailability } from "@multica/core/agents";
import { resolveFailureReasonKey } from "@multica/core/agents";
import type {
  ChatMessage,
  ChatPendingTask,
  ChatQuickAction,
  ChatSession,
  ChatWakeup,
  TaskMessagePayload,
} from "@multica/core/types";
import type { ChatTimelineItem } from "@multica/core/chat";
import { buildTimeline } from "../../common/task-transcript";
import {
  readCommandInput,
  traceEventSummary,
  traceToolArgSummary,
} from "../../common/task-transcript/trace-event-presenter";
import { OnboardingStarterCards } from "./onboarding-starter-cards";
import { TaskStatusPill } from "./task-status-pill";
import { CHAT_COLUMN, CHAT_GUTTER } from "./chat-column";
import { FOLLOW_EDGE_THRESHOLD } from "../../common/task-transcript/transcript-follow";
import { createCorrectionGuard, type CorrectionGuard } from "../../common/scroll-guard";
import { LIVE_END_ROW_ATTR, useStickToBottom } from "./stick-to-bottom";
import { chatAnchorKey, parseChatAnchor, serializeChatAnchor, type ChatAnchor } from "./chat-anchor";
import { useBindViewStateWriter, useRestoredViewState } from "../../platform";
import { JumpToLiveEndButton, useJumpToLiveEnd } from "./jump-to-live-end";
import { JumpToLastReadButton } from "./jump-to-last-read";
import { boundaryMayBeOlder, firstUnreadMessageId } from "../lib/last-read";
import { formatElapsedMs } from "../lib/format";
import {
  canonicalAnswerText,
  extractCopyText,
  liftLatestNarration,
  splitTimeline,
} from "../lib/copy-text";
import { stripChatQuickActionsProtocol } from "../lib/quick-actions";
import { interimSeqsBefore } from "../lib/interim-messages";
import { dayKey, formatDayLabel, formatMessageDateTime, formatMessageTime, formatTimeWithZone } from "./message-time";
import { useT } from "../../i18n";
import { AnnotatableAnswer } from "./annotatable-answer";
import { useChatAnnotationScope } from "./chat-annotation-context";
import { useWorkspacePaths } from "@multica/core/paths";
import { AppLink } from "../../navigation";
import { DecisionAnswerContent, noteAfterOption } from "./decision-answer-content";
import { DecisionDmCard } from "./decision-dm-card";
import { DecisionRequestCard } from "./decision-request-card";
import { DecisionWithdrawalCard } from "./decision-withdrawal-card";
import { WakeupEventRow, WakeupReplyRail } from "./wakeup-event-row";
import { stripWakeupHeader } from "@multica/core/chat/wakeup";
import { ContinuationBlock } from "./continuation-block";
import { ChatSupplementStatus } from "./chat-supplement-status";
import { useChatFirstItemIndex } from "./use-chat-first-item-index";
import { predecessorChain } from "../lib/predecessor-chain";
import { openAsksBefore, type OpenAsk } from "../lib/open-asks";
import { ChatWakeupCards, ChatWakeupDivider, useWakeupsBySourceTask } from "./chat-wakeups";

// ─── Public component ────────────────────────────────────────────────────

export type ChatMessageEnterTransition = "next" | "prev" | "fade";

interface ChatMessageListProps {
  /** Pause bottom-stick effects while a closing floating window fades out. */
  active?: boolean;
  /**
   * Names the conversation, so a later mount of it in this page session
   * reveals as soon as it lands instead of waiting out the settle window
   * (stick-to-bottom.ts). Omit to pay the settle on every mount.
   */
  revealKey?: string | null;
  /**
   * Subtle reveal transition played once the list has landed at the live end
   * (`hasReachedLiveEnd`): directional glide for archive-advance (`"next"` /
   * `"prev"`), or gentle opacity fade for direct session switches (`"fade"`).
   * Skipped entirely under reduced motion (Appearance switch or system setting).
   */
  enterTransition?: ChatMessageEnterTransition | null;
  /** The list became visible to the reader — on reveal, and on each reactivation after it. */
  onRevealed?: () => void;
  onTrailingWakeupsChange?: (ids: string[]) => void;
  messages: ChatMessage[];
  continuedFromSessionId?: string | null;
  continuedIntoSessionId?: string | null;
  /** This session's id, to find the fork children that name it as their source. */
  sessionId?: string | null;
  /**
   * The session's read cursor as the DM was opened with unread replies. The
   * list opens at the first reply after it, marks it with a "last read"
   * divider and offers a jump back while the divider is out of view. Null: the
   * DM had no unread replies, so it opens as usual.
   */
  entryLastReadAt?: string | null;
  forkedFromSessionId?: string | null;
  /** Last message copied from the source DM; the "Forked from" divider sits below it. */
  forkLastMessageId?: string | null;
  forkMessageCount?: number | null;
  /** Puts a predecessor DM's message into the composer as a quote. Without it, earlier DMs have no quote action. */
  onQuoteMessage?: (content: string) => void;
  /**
   * Session list cache (includes archived), the title source for fork links.
   * Leave undefined while it is loading so a source isn't mistaken for deleted.
   */
  sessions?: ChatSession[];
  /**
   * Server-authoritative pending-task snapshot. `null` / undefined means
   * no in-flight task — list renders without StatusPill.
   */
  pendingTask: ChatPendingTask | null | undefined;
  /** Resolved presence; pass `undefined` while loading to keep the pill copy neutral. */
  availability: AgentAvailability | undefined;
  hasOlderMessages?: boolean;
  isFetchingOlderMessages?: boolean;
  onLoadOlderMessages?: () => void;
  /** Transform assistant task text for embedded chat protocols before render/copy. */
  transformContent?: (content: string) => string;
  /** Send the full hidden prompt behind an assistant follow-up chip. */
  onQuickAction?: (action: ChatQuickAction) => void | Promise<unknown>;
  /** Put a follow-up chip's full prompt into the composer instead of sending it. */
  onEditQuickAction?: (action: ChatQuickAction) => void;
  quickActionsDisabled?: boolean;
  /**
   * Regenerate the follow-up suggestions for the session's latest assistant
   * turn (the "refresh" affordance, MUL-5149). Only offered on that turn —
   * regeneration resumes the newest provider state, so an older turn's pills
   * can't be refreshed in place.
   */
  onRegenerateQuickActions?: (message: ChatMessage) => void | Promise<unknown>;
  /**
   * Message currently awaiting its quick-actions supplement (client-only
   * marker raised by chat:done or a refresh) — renders pill skeletons under
   * that reply until chat:quick_actions resolves it.
   */
  quickActionsPendingMessageId?: string | null;
  /**
   * Message to bring into view and flash (a DM decision card's jump link).
   * Older pages are requested until it is loaded or nothing older is left.
   */
  jumpToMessageId?: string | null;
  /** Fires once per target: "landed" after the scroll, "missing" if it cannot be found. */
  onJumpSettled?: (outcome: "landed" | "missing") => void;
  /** The conversation's wakeups: dividers for wakeup turns, cards under the replies that made them. */
  wakeups?: ChatWakeup[];
}

/** How long a jumped-to message keeps its highlight. */
const FLASH_MS = 1500;
/** How long the jump keeps re-aiming while Virtuoso measures rows. */
const JUMP_AIM_MS = 1000;
/** Rows above the first unread reply that stay in view, so its divider has room. */
const LAST_READ_SCROLL_OFFSET = -16;
/** How long a restored list keeps its saved position as the target while Virtuoso lands it. */
const RESTORE_SETTLE_MS = 1000;
/** After touchend, iOS momentum keeps scrolling: no anchor writes for this long. */
const TOUCH_COAST_MS = 300;
/** A scroll this soon after wheel, key or touch input is the reader's; later ones are the list's own. */
const READER_INPUT_MS = 400;
/** Virtuoso answers a resize of a known row within this long; its scrollBy is held against then. */
const KNOWN_RESIZE_MS = 150;
/** Min gap between persisted scroll-anchor writes; the in-memory anchor stays per-frame (CHE-3234). */
const ANCHOR_PERSIST_MS = 500;

// ─── Virtuoso chrome ─────────────────────────────────────────────────────
//
// Header/Footer MUST be stable component references (module scope), never
// inline arrows in the `components` prop: an inline `components={{ Footer:
// () => … }}` creates a new component *type* every render, so React unmounts
// and remounts the whole Header/Footer subtree each time. During task
// streaming that tore down and rebuilt the entire live timeline — every row
// and every Markdown parse — on every `task:message` event, freezing the
// renderer for seconds at a time (MUL-3960). Per-render data flows through
// Virtuoso's `context` prop instead, which reaches these components as an
// ordinary prop (re-render, not remount).

interface ChatListContext {
  hasOlderMessages: boolean;
  isFetchingOlderMessages: boolean;
  continuedFromSessionId?: string | null;
  /** Earlier DMs of the continuation chain, oldest first; empty while the session list is unknown. */
  predecessors: ChatSession[];
  /** The agent's summary of the earlier DM, shown inside the continuation block instead of as a row. */
  continuationSummary?: ChatMessage;
  onQuoteMessage?: (content: string) => void;
  continuedIntoSessionId?: string | null;
  showForkHint: boolean;
  showStatusPill: boolean;
  pendingTask: ChatPendingTask | null | undefined;
  liveTaskMessages: readonly TaskMessagePayload[] | undefined;
  availability: AgentAvailability | undefined;
  /** Agent behind each fired-wakeup task, so its running pill joins the rail. */
  wakeupAgentByTask: ReadonlyMap<string, string>;
  /** The live assistant row is showing, so it owns the reply avatar. */
  hasLive: boolean;
}

/**
 * One Virtuoso row. A live (still-streaming) task and the persisted assistant
 * message it becomes share ONE key — `task:<taskId>` — so the handoff replaces
 * this item's data in place instead of unmounting a Footer subtree and mounting
 * a different row (MUL-4922). That identity is what keeps an already-rendered
 * Mermaid diagram or HTML iframe mounted across task completion.
 */
type ChatRenderItem =
  | {
      key: string;
      kind: "message";
      message: ChatMessage;
      taskId: string | null;
      /** First message of its (local) calendar day — gets a day separator. */
      dayStart: boolean;
      /** A reply carried over from the earlier DM's last turn; its tool steps stay there. */
      carriedReply: boolean;
      /** compaction_summary only: the open asks of the last assistant message before it (CHE-4438). */
      openAsks?: OpenAsk[];
      /** Seqs of the persisted interim rows right above this turn's reply (see interim-messages.ts). */
      interimSeqs?: ReadonlySet<number>;
    }
  | { key: string; kind: "live"; taskId: string; interimSeqs?: ReadonlySet<number> };

/**
 * Row key for a persisted message. The assistant reply carrying a task_id keys
 * on the task so it can inherit the live row; everything else keys on its own
 * id. A compact turn persists a compaction summary under the same task_id as
 * its reply, so the summary never claims the task key, and `claimed` makes any
 * other repeat fall back to its own id: duplicate keys orphan Virtuoso's rows.
 */
function messageRowKey(message: ChatMessage, claimed: Set<string>): string {
  if (message.role !== "assistant" || !message.task_id || message.message_kind === "compaction_summary") {
    return message.id;
  }
  const key = `task:${message.task_id}`;
  if (claimed.has(key)) return message.id;
  claimed.add(key);
  return key;
}

function ChatListHeader({ context }: { context?: ChatListContext }) {
  const { t } = useT("chat");
  return (
    <div className={cn(CHAT_COLUMN, "pt-4")}>
      {context && (context.continuedFromSessionId || context.continuationSummary || context.predecessors.length > 0) && (
        <ContinuationBlock
          continuedFromSessionId={context.continuedFromSessionId}
          summary={context.continuationSummary}
          predecessors={context.predecessors}
          onQuoteMessage={context.onQuoteMessage}
        />
      )}
      {/* Zero height, always: a banner that takes room above index 0 (or a slot reserved
          for one) is a header size Virtuoso has to estimate, restore against and re-measure.
          The pill floats over the oldest row instead, so the fetch moves nothing. */}
      <div data-older-loading-slot="" className="relative h-0" aria-live="polite">
        {context?.isFetchingOlderMessages ? (
          <div className="pointer-events-none absolute inset-x-0 top-1 z-10 flex justify-center">
            <span className="rounded-full bg-background/90 px-3 py-0.5 text-caption text-muted-foreground shadow-floating">
              {t(($) => $.message_list.loading_older)}
            </span>
          </div>
        ) : null}
      </div>
    </div>
  );
}

function AnimatedStatusPillSlot({
  pendingTask,
  taskMessages,
  availability,
  wakeupAgentId,
  avatar,
}: {
  pendingTask: ChatPendingTask;
  taskMessages: readonly TaskMessagePayload[];
  availability: AgentAvailability | undefined;
  /** Fork: a wakeup-fired task keeps its wakeup reply rail around the pill. */
  wakeupAgentId?: string;
  avatar?: boolean;
}) {
  const isPresent = useIsPresent();
  const reduceMotion = useReducedMotion();
  return (
    <motion.div
      inert={!isPresent}
      initial={reduceMotion ? false : { opacity: 0, y: 4 }}
      animate={{
        opacity: 1,
        y: 0,
        transition: { duration: reduceMotion ? 0 : UI_MOTION_DURATION.fast, ease: UI_EASE_OUT },
      }}
      exit={{
        opacity: 0,
        y: reduceMotion ? 0 : 4,
        transition: { duration: reduceMotion ? 0 : UI_MOTION_DURATION.micro, ease: UI_EASE_IN },
      }}
    >
      <WithWakeupRail agentId={wakeupAgentId} avatar={avatar}>
        <TaskStatusPill
          pendingTask={pendingTask}
          taskMessages={taskMessages}
          availability={availability}
        />
      </WithWakeupRail>
    </motion.div>
  );
}

// The Footer now carries only the status pill — task chrome, not content. The
// live timeline moved into a real row so it can keep its identity when the
// task completes (see ChatRenderItem).
//
// The container always renders (even with no pill) so the list keeps a
// constant bottom inset: without it the last row's own py-2 was the only gap
// between the final reply (and its follow-up pills) and the composer.
function ChatListFooter({ context }: { context?: ChatListContext }) {
  const { t } = useT("chat");
  return (
    <div className={cn(CHAT_COLUMN, "pb-4 space-y-4")}>
      {context?.continuedIntoSessionId && (
        <ContinuationAnnouncement sessionId={context.continuedIntoSessionId} />
      )}
      {context?.showForkHint && (
        <p className="text-caption text-muted-foreground">{t(($) => $.message_list.fork_hint)}</p>
      )}
      <AnimatePresence initial={false}>
        {context?.showStatusPill && context.pendingTask ? (
          <AnimatedStatusPillSlot
            key={context.pendingTask.task_id ?? "status-pill"}
            pendingTask={context.pendingTask}
            taskMessages={context.liveTaskMessages ?? []}
            availability={context.availability}
            wakeupAgentId={context.wakeupAgentByTask.get(context.pendingTask.task_id ?? "")}
            avatar={!context.hasLive}
          />
        ) : null}
      </AnimatePresence>
    </div>
  );
}

function WithWakeupRail({ agentId, avatar = true, children }: { agentId?: string; avatar?: boolean; children: ReactNode }) {
  return agentId ? <WakeupReplyRail agentId={agentId} avatar={avatar}>{children}</WakeupReplyRail> : <>{children}</>;
}

function ContinuationAnnouncement({ sessionId }: { sessionId: string }) {
  const { t } = useT("chat");
  const wsPaths = useWorkspacePaths();
  const href = `${wsPaths.chat()}?session=${encodeURIComponent(sessionId)}`;
  return (
    <p className="text-caption text-muted-foreground py-2">
      <AppLink href={href} className="underline underline-offset-2 hover:text-foreground">
        {t(($) => $.message_list.continued_in)}
      </AppLink>
    </p>
  );
}

function chatSessionHref(wsPaths: ReturnType<typeof useWorkspacePaths>, sessionId: string) {
  return `${wsPaths.chat()}?session=${encodeURIComponent(sessionId)}`;
}

// Dimmed divider drawn inside the row of the last copied message. `source`
// undefined = session list not loaded yet; null = loaded but the source isn't
// in it (deleted / no access), so there is nothing to link to.
/** Marks where the reader stopped: the replies below it were unread when the DM opened. */
function LastReadDivider() {
  const { t } = useT("chat");
  return (
    <div
      role="separator"
      aria-label={t(($) => $.message_list.last_read_divider)}
      data-last-read-divider=""
      className="mb-3 flex items-center gap-3 text-caption text-brand"
    >
      <span aria-hidden="true" className="h-px flex-1 bg-brand/40" />
      <span aria-hidden="true">{t(($) => $.message_list.last_read_divider)}</span>
      <span aria-hidden="true" className="h-px flex-1 bg-brand/40" />
    </div>
  );
}

function ForkDivider({
  sourceId,
  source,
  copiedCount,
}: {
  sourceId: string;
  source: ChatSession | null | undefined;
  copiedCount?: number | null;
}) {
  const { t } = useT("chat");
  const wsPaths = useWorkspacePaths();
  const sourceTitle = source === null
    ? t(($) => $.message_list.forked_from_deleted)
    : `${t(($) => $.message_list.forked_from)} ${source?.title.trim() || t(($) => $.message_list.original_dm)}`;
  const copied = typeof copiedCount === "number"
    ? t(($) => $.message_list.copied_count, { count: copiedCount })
    : null;
  return (
    <div className="mt-4 flex items-center gap-3 text-caption text-muted-foreground">
      {/* Only the rule is the separator: a separator's children are
          presentational, which would hide the source link. */}
      <span
        role="separator"
        aria-label={copied ? `${sourceTitle} · ${copied}` : sourceTitle}
        className="h-px min-w-4 flex-1 bg-border"
      />
      <span className="max-w-full text-center">
        {source === null ? (
          sourceTitle
        ) : (
          <>
            {t(($) => $.message_list.forked_from)}{" "}
            <AppLink href={chatSessionHref(wsPaths, sourceId)} className="underline underline-offset-2 hover:text-foreground">
              {source?.title.trim() || t(($) => $.message_list.original_dm)}
            </AppLink>
          </>
        )}
        {copied && ` · ${copied}`}
      </span>
      <span className="h-px min-w-4 flex-1 bg-border" aria-hidden />
    </div>
  );
}

function ForkedIntoAnnouncement({ child }: { child: ChatSession }) {
  const { t } = useT("chat");
  const wsPaths = useWorkspacePaths();
  return (
    <p className="text-caption text-muted-foreground py-2">
      {t(($) => $.message_list.forked_into)}{" "}
      <AppLink href={chatSessionHref(wsPaths, child.id)} className="underline underline-offset-2 hover:text-foreground">
        {child.title.trim() || t(($) => $.message_list.new_dm)}
      </AppLink>
    </p>
  );
}

/**
 * Groups fork children under the source message they copied up to, oldest
 * first. A child whose source message is not in `messages` (older page, or a
 * fork made before the pointer existed) goes under the last message created at
 * or before it, or in `before` — rendered above the first message — when it
 * predates them all.
 */
function forkChildrenByMessage(messages: ChatMessage[], children: ChatSession[]) {
  const after = new Map<string, ChatSession[]>();
  const before: ChatSession[] = [];
  if (messages.length === 0) return { before, after };
  const loaded = new Set(messages.map((m) => m.id));
  const sorted = [...children].sort((a, b) => a.created_at.localeCompare(b.created_at));
  for (const child of sorted) {
    const pointed = child.fork_source_message_id;
    const anchor = pointed && loaded.has(pointed)
      ? pointed
      : messages.findLast((m) => m.created_at <= child.created_at)?.id;
    if (anchor) after.set(anchor, [...(after.get(anchor) ?? []), child]);
    else before.push(child);
  }
  return { before, after };
}

const LIST_COMPONENTS: Components<ChatRenderItem, ChatListContext> = {
  Header: ChatListHeader,
  Footer: ChatListFooter,
};

// Box of a node: an element's own box, a text node's line boxes (measured with
// a Range, so no marker element is added to the message).
function rectOf(node: Node): DOMRect {
  if (node.nodeType === Node.ELEMENT_NODE) return (node as Element).getBoundingClientRect();
  const range = document.createRange();
  range.selectNodeContents(node);
  return range.getBoundingClientRect();
}

// First child (element or visible text) whose box still reaches below the
// viewport top: the content the reader is looking at inside its parent. Text
// nodes count: a paragraph's plain text must win over a later `<strong>`.
function firstReaching(parent: Node, viewportTop: number): Node | undefined {
  for (const child of parent.childNodes) {
    const isText = child.nodeType === Node.TEXT_NODE;
    if (!isText && child.nodeType !== Node.ELEMENT_NODE) continue;
    if (isText && !child.textContent?.trim()) continue;
    if (rectOf(child).bottom > viewportTop) return child;
  }
  return undefined;
}

// Index of the first character at or after `from` whose line reaches below
// `edge`, or -1. The box of [0, n) only grows with n, so it is bisected.
function charReaching(node: Text, from: number, edge: number): number {
  const prefix = document.createRange();
  prefix.setStart(node, 0);
  let lo = from + 1;
  let hi = node.data.length;
  prefix.setEnd(node, hi);
  if (hi < lo || prefix.getBoundingClientRect().bottom <= edge) return -1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    prefix.setEnd(node, mid);
    if (prefix.getBoundingClientRect().bottom > edge) hi = mid;
    else lo = mid + 1;
  }
  return lo - 1;
}

// The visible character the reader is on: the first non-blank character at or
// below the viewport top (the last visible line when none starts there), as a
// live Range. It follows text inserted before it, and reflow inside the node
// moves it where the node's own box would not.
function firstVisibleChar(node: Text, viewportTop: number): Range | undefined {
  const text = node.data;
  let at = charReaching(node, 0, viewportTop);
  if (at < 0) return undefined;
  const probe = document.createRange();
  probe.setStart(node, at);
  probe.setEnd(node, at + 1);
  const line = probe.getBoundingClientRect();
  if (line.top < viewportTop) {
    const next = charReaching(node, at + 1, line.bottom + 0.5);
    if (next >= 0) at = next;
  }
  while (at < text.length && !text[at]!.trim()) at++;
  if (at >= text.length) return undefined;
  const char = document.createRange();
  char.setStart(node, at);
  char.setEnd(node, at + 1);
  return char;
}

// Box of the reading point. A character Range that was replaced under us (the
// node's data was rewritten, the character is gone) has no position: undefined.
function pointRect(point: Node, char: Range | undefined): DOMRect | undefined {
  if (!point.isConnected) return undefined;
  if (!char) return rectOf(point);
  if (char.collapsed || char.startContainer !== point) return undefined;
  const box = char.getBoundingClientRect();
  // A character with no rendered box (collapsed whitespace at a wrap) reports an
  // all-zero rect at the page origin: that is no position, not the viewport top.
  if (box.width === 0 && box.height === 0) return undefined;
  return box;
}

export function ChatMessageList({
  active = true,
  revealKey = null,
  enterTransition = null,
  onRevealed,
  onTrailingWakeupsChange,
  messages,
  continuedFromSessionId,
  continuedIntoSessionId,
  sessionId,
  entryLastReadAt = null,
  forkedFromSessionId,
  forkLastMessageId,
  forkMessageCount,
  onQuoteMessage,
  sessions,
  pendingTask,
  availability,
  hasOlderMessages = false,
  isFetchingOlderMessages = false,
  onLoadOlderMessages,
  transformContent,
  onQuickAction,
  onEditQuickAction,
  quickActionsDisabled = false,
  onRegenerateQuickActions,
  quickActionsPendingMessageId = null,
  jumpToMessageId: requestedJumpId = null,
  onJumpSettled: onRequestedJumpSettled,
  wakeups,
}: ChatMessageListProps) {
  // An annotation edit whose source row is not rendered asks for the same jump.
  const { revealMessageId, onRevealMissing } = useChatAnnotationScope();
  const jumpToMessageId = requestedJumpId ?? revealMessageId ?? null;
  const onJumpSettled = useCallback((outcome: "landed" | "missing") => {
    if (requestedJumpId) onRequestedJumpSettled?.(outcome);
    else if (outcome === "missing") onRevealMissing?.();
  }, [requestedJumpId, onRequestedJumpSettled, onRevealMissing]);
  const scrollRef = useRef<HTMLDivElement>(null);
  const [scrollContainerEl, setScrollContainerEl] = useState<HTMLDivElement | null>(null);
  const setScrollContainerRef = useCallback((node: HTMLDivElement | null) => {
    scrollRef.current = node;
    setScrollContainerEl(node);
  }, []);
  const virtuosoRef = useRef<VirtuosoHandle>(null);
  // The bottom-stick corrects through Virtuoso, never by writing `scrollTop`
  // on the container: `scrollHeight` is an estimate over the unrendered rows,
  // so the pixel bottom moves as Virtuoso measures (see stick-to-bottom.ts).
  const pinToLiveEnd = useCallback(() => {
    virtuosoRef.current?.scrollToIndex({ index: "LAST", align: "end" });
  }, []);
  const { isFollowing, onContentHeightChanged, disengage, hasReachedLiveEnd } = useStickToBottom(
    scrollContainerEl,
    pinToLiveEnd,
    active,
    revealKey,
  );
  useEffect(() => {
    if (active && hasReachedLiveEnd) onRevealed?.();
  }, [active, hasReachedLiveEnd, onRevealed]);
  // WebKit has no native scroll anchoring and Virtuoso's rows opt out of it, so
  // a row that starts above the viewport and grows late (image, embed, expanded
  // block) pushes the reader's message down. The reader's reading anchor is the
  // message row at the viewport top, narrowed to the deepest element or text still
  // reaching below that edge (the visible content point inside a tall message),
  // and where it sits from the edge; after any resize batch it is put back
  // there. It is a measured position, not a sum of deltas: growth below the
  // anchor never moves it, growth above it moves it back once, even when it
  // happens inside the same message. The first observation of a row is only a
  // baseline; the live-end follow owns its own pin (CHE-4638).
  const isFollowingRef = useRef(isFollowing);
  isFollowingRef.current = isFollowing;
  const readingAnchor = useRef<{
    id: string;
    top: number;
    point: Node;
    ancestors: { element: Element; top: number }[];
    char: Range | undefined;
    pointTop: number;
    /** `scrollTop` when the anchor was measured, to carry it across a scroll. */
    scrollTop: number;
  } | null>(null);
  // A restored list holds its saved position (a fixed target) until the reader
  // moves or the list has had RESTORE_SETTLE_MS to land; before then a scroll
  // event is Virtuoso landing it, not the reader. Other lists anchor on input.
  const restoreUntil = useRef(0);
  const readerMoved = useRef(false);
  const restoreTarget = useRef<{ id: string; top: number } | null>(null);
  // False until the restore has landed, the reader moved, or RESTORE_SETTLE_MS
  // passed: the ranges Virtuoso reports before then are not the reader's position.
  const [restoreSettled, setRestoreSettled] = useState(false);
  const captureAnchor = useCallback(() => {
    const scroller = scrollRef.current;
    if (!scroller) return;
    const viewportTop = scroller.getBoundingClientRect().top;
    for (const row of scroller.querySelectorAll("[data-message-id]")) {
      const { top, bottom } = row.getBoundingClientRect();
      if (bottom <= viewportTop) continue;
      let point: Node = row;
      for (let next = firstReaching(point, viewportTop); next; next = firstReaching(point, viewportTop)) {
        point = next;
      }
      const char = point.nodeType === Node.TEXT_NODE ? firstVisibleChar(point as Text, viewportTop) : undefined;
      readingAnchor.current = {
        id: row.getAttribute("data-message-id")!,
        top: top - viewportTop,
        point,
        ancestors: (() => {
          const nodes: { element: Element; top: number }[] = [];
          for (let parent = point.parentElement; parent && parent !== row; parent = parent.parentElement) {
            nodes.push({ element: parent, top: parent.getBoundingClientRect().top - viewportTop });
          }
          return nodes;
        })(),
        char,
        pointTop: (char ? char.getBoundingClientRect() : rectOf(point)).top - viewportTop,
        scrollTop: scroller.scrollTop,
      };
      return;
    }
  }, []);
  // The saved row is where Virtuoso starts rendering (overscan included), not
  // what the reader sees. Once it sits at its saved offset the list has landed:
  // anchor the row at the viewport top from then on.
  const landRestore = useCallback(() => {
    const scroller = scrollRef.current;
    const target = restoreTarget.current;
    if (!scroller || !target) return;
    const row = scroller.querySelector(`[data-message-id="${CSS.escape(target.id)}"]`);
    if (!row) return;
    const top = row.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
    // Virtuoso placed the row against estimated heights above it; measuring
    // moved it. Settle it onto the saved offset instead of giving up.
    if (Math.abs(top - target.top) > 2) {
      if (Date.now() >= restoreUntil.current) return;
      scroller.scrollTop += top - target.top;
      // The browser clamps a write past the scroll extent, which is still
      // growing while rows measure: stay unlanded until a later measurement
      // or scroll event finds the row on its saved offset.
      const after = row.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
      if (Math.abs(after - target.top) > 2) return;
    }
    restoreTarget.current = null;
    setRestoreSettled(true);
    captureAnchor();
  }, [captureAnchor]);
  // Two writers on one scroller (CHE-11028): our correction and Virtuoso
  // re-measuring against it can chase each other, one flip per frame, so
  // alternating corrections are damped by the shared guard. And on iOS Safari a
  // `scrollTop` write while the finger is down, or while its momentum runs,
  // fights the compositor's own offset frame by frame: the reader's gesture
  // owns the scroller until it has settled.
  const correctionGuard = useRef<CorrectionGuard | null>(null);
  correctionGuard.current ??= createCorrectionGuard();
  const touchingUntil = useRef(0);
  const holdAnchor = useCallback(() => {
    const scroller = scrollRef.current;
    const anchor = readingAnchor.current;
    if (!scroller || !anchor) return;
    if (touchingUntil.current > Date.now()) return captureAnchor();
    // The content point can be re-rendered away when an inline chip hydrates.
    const pointBox = pointRect(anchor.point, anchor.char);
    if (!pointBox) {
      // RichContent can replace the anchored text node while an entity chip
      // hydrates. Its nearest surviving block keeps the original reading point.
      const row = scroller.querySelector(`[data-message-id="${CSS.escape(anchor.id)}"]`);
      if (!row) return;
      // With no surviving ancestor the row itself is the anchor.
      const container =
        anchor.ancestors.find(({ element }) => element.isConnected && row.contains(element)) ??
        { element: row, top: anchor.top };
      const delta =
        container.element.getBoundingClientRect().top -
        scroller.getBoundingClientRect().top -
        container.top;
      if (Math.abs(delta) < 1) return;
      if (!correctionGuard.current!.allow(delta)) return captureAnchor();
      scroller.scrollTop += delta;
      captureAnchor();
      return;
    }
    const delta = pointBox.top - scroller.getBoundingClientRect().top - anchor.pointTop;
    if (Math.abs(delta) < 1) return;
    if (!correctionGuard.current!.allow(delta)) return captureAnchor();
    scroller.scrollTop += delta;
    // Our own write is not a scroll the reader made: keep the anchor's reference in step.
    anchor.scrollTop = scroller.scrollTop;
  }, [captureAnchor]);
  const rowHeights = useRef(new WeakMap<Element, number>());
  // A row resized in this frame whose observer has not been delivered yet. The scroll
  // event of a reader moving in that same frame arrives first: capturing now would
  // measure the anchor on the new layout and the growth would never be corrected.
  const lastReaderInput = useRef(0);
  // When a row we already knew changed height. Virtuoso compensates rows it mounts and
  // measures while the reader scrolls up by itself, exactly; only its answer to a
  // resize of a known row (a chip hydrating, an image landing) stacks on our hold.
  const lastKnownRowResize = useRef(0);
  const hasPendingRowResize = useCallback(() => {
    const scroller = scrollRef.current;
    // Only a reader's own scroll is carried: a hidden list, or a scroll with no input
    // behind it (restore, tab switch), is measured afresh.
    if (!scroller || scroller.clientHeight === 0) return false;
    for (const row of scroller.querySelectorAll("[data-message-id]")) {
      const known = rowHeights.current.get(row);
      const height = row.getBoundingClientRect().height;
      if (known !== undefined && known > 0 && height > 0 && Math.abs(known - height) >= 1) return true;
    }
    return false;
  }, []);
  // Carry the anchor across the reader's scroll without re-measuring it: everything
  // in the viewport moved up by the scrolled distance.
  const carryAnchor = useCallback(() => {
    const scroller = scrollRef.current;
    const anchor = readingAnchor.current;
    if (!scroller || !anchor) return;
    const scrolled = scroller.scrollTop - anchor.scrollTop;
    anchor.top -= scrolled;
    anchor.pointTop -= scrolled;
    for (const ancestor of anchor.ancestors) ancestor.top -= scrolled;
    anchor.scrollTop = scroller.scrollTop;
  }, []);
  useEffect(() => {
    if (!scrollContainerEl) return;
    // Virtuoso answers a resized row above the viewport, while the reader scrolls up,
    // with its own `scrollBy` of that row's height change. It lands after our hold and
    // on top of it (the same growth corrected twice), and the scroll event it raises
    // would be taken for the reader's. Re-measure the reading point right after it.
    const virtuosoScrollBy = scrollContainerEl.scrollBy;
    scrollContainerEl.scrollBy = function (this: Element, ...args: Parameters<typeof virtuosoScrollBy>) {
      const anchor = readingAnchor.current;
      // Our hold already puts the reading point back for a resize of a known row, so
      // Virtuoso's answer to the same resize would count it twice: ours is the single
      // correction. Only against an anchor measured at this very offset: input arrives
      // before its scroll event, and an anchor captured on it is still where the reader
      // WAS. Rows Virtuoso mounts and measures itself are not ours to hold (a remount's
      // restore lands through them), so those scrollBy calls run untouched.
      if (
        anchor &&
        Math.abs(anchor.scrollTop - scrollContainerEl.scrollTop) < 2 &&
        readerMoved.current &&
        !restoreTarget.current &&
        !isFollowingRef.current() &&
        scrollContainerEl.clientHeight > 0 &&
        (Date.now() - lastKnownRowResize.current <= KNOWN_RESIZE_MS || hasPendingRowResize())
      ) {
        holdAnchor();
        anchor.scrollTop = scrollContainerEl.scrollTop;
        return;
      }
      virtuosoScrollBy.apply(this, args);
    } as typeof virtuosoScrollBy;
    const mark = () => {
      lastReaderInput.current = Date.now();
      readerMoved.current = true;
      restoreTarget.current = null;
      setRestoreSettled(true);
      captureAnchor();
    };
    const onScroll = () => {
      landRestore();
      const restored = restoreUntil.current > 0;
      if (readerMoved.current || (restored && Date.now() >= restoreUntil.current)) {
        if (Date.now() - lastReaderInput.current <= READER_INPUT_MS && hasPendingRowResize()) carryAnchor();
        else captureAnchor();
      }
    };
    const onTouchStart = () => {
      touchingUntil.current = Infinity;
      mark();
    };
    const onTouchEnd = (e: Event) => {
      if ((e as TouchEvent).touches?.length) return;
      touchingUntil.current = Date.now() + TOUCH_COAST_MS;
    };
    const events = ["wheel", "keydown"] as const;
    for (const e of events) scrollContainerEl.addEventListener(e, mark, { passive: true });
    scrollContainerEl.addEventListener("touchstart", onTouchStart, { passive: true });
    scrollContainerEl.addEventListener("touchend", onTouchEnd, { passive: true });
    scrollContainerEl.addEventListener("touchcancel", onTouchEnd, { passive: true });
    scrollContainerEl.addEventListener("scroll", onScroll, { passive: true });
    return () => {
      delete (scrollContainerEl as { scrollBy?: unknown }).scrollBy;
      for (const e of events) scrollContainerEl.removeEventListener(e, mark);
      scrollContainerEl.removeEventListener("touchstart", onTouchStart);
      scrollContainerEl.removeEventListener("touchend", onTouchEnd);
      scrollContainerEl.removeEventListener("touchcancel", onTouchEnd);
      scrollContainerEl.removeEventListener("scroll", onScroll);
    };
  }, [scrollContainerEl, captureAnchor, landRestore, holdAnchor, hasPendingRowResize, carryAnchor]);
  const rowObserver = useRef<ResizeObserver | null>(null);
  const observeRow = useCallback(
    (node: HTMLDivElement | null) => {
      if (!node || typeof ResizeObserver === "undefined") return;
      rowObserver.current ??= new ResizeObserver((entries) => {
        let resized = false;
        for (const { target, borderBoxSize } of entries) {
          // A row Virtuoso unmounted reports 0 on its way out; not a resize.
          if (!target.isConnected) continue;
          const height = borderBoxSize?.[0]?.blockSize ?? target.getBoundingClientRect().height;
          const prev = rowHeights.current.get(target);
          rowHeights.current.set(target, height);
          if (prev !== undefined && prev !== height) {
            resized = true;
            lastKnownRowResize.current = Date.now();
          }
        }
        landRestore();
        if (resized && !isFollowingRef.current()) holdAnchor();
      });
      rowObserver.current.observe(node);
    },
    [holdAnchor, landRestore],
  );
  useEffect(
    () => () => {
      rowObserver.current?.disconnect();
      rowObserver.current = null;
    },
    [],
  );
  // Soft edge fade hinting more content above/below. Kept small so it barely
  // grazes full-bleed previews (image / HTML) at the edges.
  const fadeStyle = useScrollFade(scrollRef, 16);
  const reduceMotion = useReducedMotion();
  const playedTransition = hasReachedLiveEnd && !reduceMotion ? enterTransition : null;
  const enterClass =
    playedTransition === "next"
      ? "animate-chat-enter-next"
      : playedTransition === "prev"
        ? "animate-chat-enter-prev"
        : playedTransition === "fade"
          ? "animate-chat-enter-fade"
          : undefined;

  const pendingTaskId = pendingTask?.task_id ?? null;
  const wakeupsBySourceTask = useWakeupsBySourceTask(wakeups);
  const wakeupById = useMemo(() => new Map((wakeups ?? []).map((w) => [w.id, w])), [wakeups]);

  // The session's newest assistant turn — the only one whose quick actions can
  // be refreshed (regeneration resumes the newest provider state). Computed off
  // the persisted list so the affordance tracks the real tail, not a live row.
  const latestAssistantMessageId = useMemo(() => {
    for (let i = messages.length - 1; i >= 0; i--) {
      const m = messages[i];
      if (m && m.role === "assistant" && m.task_id) return m.id;
    }
    return null;
  }, [messages]);

  // Mika's onboarding opening self-describes (message_kind stamped by the
  // completion path — the hidden kickoff row never reaches clients) and
  // carries the product's starter cards instead of that turn's quick-action
  // chips (MUL-5765).
  const starterCardsMessageId = useMemo(
    () =>
      messages.find(
        (m) => m.role === "assistant" && m.message_kind === "onboarding_opening",
      )?.id ?? null,
    [messages],
  );

  // Once the assistant message for this pending task has landed in the
  // messages list, AssistantMessage owns its rendering — suppress the live
  // timeline (and pill) to avoid rendering the same content in two places
  // during the invalidate → refetch window.
  const pendingAlreadyPersisted = !!pendingTaskId && messages.some(
    (m) => m.role === "assistant" && m.task_id === pendingTaskId,
  );

  // Live timeline for the in-flight task. useRealtimeSync keeps this cache
  // current via setQueryData on task:message events. Only used here to decide
  // whether the live row exists and to feed the status pill — the row itself
  // reads the same cache entry through AssistantMessage.
  const showLiveTimeline = !!pendingTaskId && !pendingAlreadyPersisted;
  const canFetchLiveTimeline = isTaskMessageTaskId(pendingTaskId) && !pendingAlreadyPersisted;
  const { data: liveTaskMessages } = useQuery({
    ...taskMessagesOptions(pendingTaskId ?? ""),
    enabled: canFetchLiveTimeline,
  });
  const hasLive = showLiveTimeline && (liveTaskMessages?.length ?? 0) > 0;
  const showStatusPill = !!pendingTaskId && !pendingAlreadyPersisted && !!pendingTask;

  // Persisted messages plus, while a task is in flight, one synthetic trailing
  // row for it. When the assistant message persists, `hasLive` goes false and
  // the message takes the SAME key at the SAME position — an in-place data
  // swap, not a remount. The onboarding kickoff is a server-authored carrier
  // for Mika's first task, not something the member typed, so it never becomes
  // a visible bubble.
  //
  // A rolled-over DM opens with the agent's summary and, when the old run was
  // still going, that run's final reply (CHE-2119). The summary moves into the
  // continuation block; the reply (carried_from_session_id) keeps only its
  // text, because the tool steps belong to the earlier DM.
  const continuationSummary = useMemo(
    () => (hasOlderMessages ? undefined : messages.find((m) => m.message_kind === "continuation_summary")),
    [messages, hasOlderMessages],
  );
  const renderItems: ChatRenderItem[] = useMemo(() => {
    const claimedKeys = new Set<string>();
    const items: ChatRenderItem[] = messages
      .filter(
        (message) =>
          message.message_kind !== "onboarding_kickoff" &&
          message !== continuationSummary &&
          // The quote card replaces the plain "Decision recorded" line; one
          // without a card (legacy row) still renders as text.
          !(message.message_kind === "decision_reference" && message.decision_ref),
      )
      .map((message, i, visible) => ({
        key: messageRowKey(message, claimedKeys),
        kind: "message" as const,
        message,
        taskId: message.task_id ?? null,
        dayStart: i === 0 || dayKey(message.created_at) !== dayKey(visible[i - 1]!.created_at),
        carriedReply: !!message.carried_from_session_id,
        ...(message.role === "assistant" && message.task_id
          ? { interimSeqs: interimSeqsBefore(messages, messages.indexOf(message)) }
          : {}),
        ...(message.message_kind === "compaction_summary"
          ? { openAsks: openAsksBefore(messages, messages.indexOf(message)) }
          : {}),
      }));
    if (hasLive && pendingTaskId) {
      items.push({
        key: `task:${pendingTaskId}`,
        kind: "live",
        taskId: pendingTaskId,
        interimSeqs: interimSeqsBefore(messages, messages.length),
      });
    }
    return items;
  }, [messages, hasLive, pendingTaskId, continuationSummary]);

  // Last-read divider. The first unread reply is only known once the page
  // holding the cursor has loaded: while the oldest loaded message is already
  // unread and older pages exist, the divider would sit on the wrong row.
  const lastReadBoundaryPending = hasOlderMessages && boundaryMayBeOlder(messages, entryLastReadAt);
  // The reader answered, so the unread block is no longer news. Messages that
  // arrive after the ones the list opened with are the only ones that count.
  const openedTailId = useRef<string | null>(null);
  if (openedTailId.current === null && messages.length > 0) {
    openedTailId.current = messages[messages.length - 1]!.id;
  }
  const answeredSinceOpen = useMemo(() => {
    const tail = openedTailId.current;
    const at = tail ? messages.findIndex((m) => m.id === tail) : -1;
    return at >= 0 && messages.slice(at + 1).some((m) => m.role === "user");
  }, [messages]);
  const firstUnreadId = useMemo(
    () =>
      answeredSinceOpen || lastReadBoundaryPending
        ? null
        : firstUnreadMessageId(
            renderItems.flatMap((item) => (item.kind === "message" ? [item.message] : [])),
            entryLastReadAt,
          ),
    [answeredSinceOpen, lastReadBoundaryPending, renderItems, entryLastReadAt],
  );
  const firstUnreadIndex = firstUnreadId
    ? renderItems.findIndex((item) => item.kind === "message" && item.message.id === firstUnreadId)
    : -1;

  const jumpToLoadedMessage = useCallback(
    (id: string) => {
      const index = renderItems.findIndex((item) => item.kind === "message" && item.message.id === id);
      if (index >= 0) virtuosoRef.current?.scrollToIndex({ index, align: "center", behavior: "auto" });
    },
    [renderItems],
  );

  // Jump to a message: scroll once it is loaded, ask for older pages until it
  // is, and settle "missing" when none are left. The target is settled once so
  // a re-render (or the caller clearing it) never re-scrolls or re-flashes.
  const [flashId, setFlashId] = useState<string | null>(null);
  // Set once a jump has landed: the list is shown where it landed rather than
  // staying hidden until the newest message is in view.
  const [jumped, setJumped] = useState(false);
  const settledJumpRef = useRef<string | null>(null);
  useEffect(() => {
    if (!jumpToMessageId) {
      settledJumpRef.current = null;
      return;
    }
    // Virtuoso mounts only once the scroll container exists.
    if (settledJumpRef.current === jumpToMessageId || !scrollContainerEl) return;
    const index = renderItems.findIndex(
      (item) => item.kind === "message" && item.message.id === jumpToMessageId,
    );
    if (index >= 0) {
      settledJumpRef.current = jumpToMessageId;
      const reduceMotion = prefersReducedMotion();
      // The live-end follow would pull the list straight back to the newest
      // message; and while the list is still hidden waiting for that, the jump
      // is the first thing the reader should see, so it lands without animation.
      disengage();
      virtuosoRef.current?.scrollToIndex({
        index,
        align: "center",
        behavior: reduceMotion || !hasReachedLiveEnd ? "auto" : "smooth",
      });
      setJumped(true);
      setFlashId(jumpToMessageId);
      onJumpSettled?.("landed");
    } else if (hasOlderMessages) {
      if (!isFetchingOlderMessages) onLoadOlderMessages?.();
    } else {
      settledJumpRef.current = jumpToMessageId;
      onJumpSettled?.("missing");
    }
  }, [jumpToMessageId, scrollContainerEl, renderItems, hasOlderMessages, isFetchingOlderMessages, onLoadOlderMessages, onJumpSettled, disengage, hasReachedLiveEnd]);
  useEffect(() => {
    if (!flashId) return;
    const timer = setTimeout(() => setFlashId(null), FLASH_MS);
    return () => clearTimeout(timer);
  }, [flashId]);
  // Virtuoso re-positions as it measures rows, and the open-at-newest scroll
  // can land after the jump. Re-aim until the target sits inside the viewport,
  // for a short window, and give up the moment the reader scrolls.
  useEffect(() => {
    if (!flashId || !scrollContainerEl) return;
    const target = renderItems.findIndex(
      (item) => item.kind === "message" && item.message.id === flashId,
    );
    if (target < 0) return;
    let frame = 0;
    let cancelled = false;
    const stop = () => {
      cancelled = true;
      cancelAnimationFrame(frame);
    };
    const deadline = performance.now() + JUMP_AIM_MS;
    const aim = () => {
      if (cancelled || performance.now() > deadline) return;
      const row = scrollContainerEl.querySelector(`[data-message-id="${CSS.escape(flashId)}"]`);
      const view = scrollContainerEl.getBoundingClientRect();
      const rect = row?.getBoundingClientRect();
      const inView = !!rect && rect.height > 0 && rect.top >= view.top && rect.bottom <= view.bottom;
      if (!inView) virtuosoRef.current?.scrollToIndex({ index: target, align: "center", behavior: "auto" });
      frame = requestAnimationFrame(aim);
    };
    frame = requestAnimationFrame(aim);
    scrollContainerEl.addEventListener("wheel", stop, { passive: true });
    scrollContainerEl.addEventListener("touchstart", stop, { passive: true });
    return () => {
      stop();
      scrollContainerEl.removeEventListener("wheel", stop);
      scrollContainerEl.removeEventListener("touchstart", stop);
    };
  // renderItems is read once at landing; later rows must not restart the aim.
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [flashId, scrollContainerEl]);

  const firstItemIndex = useChatFirstItemIndex(renderItems.map((item) => item.key));
  const firstIndex = renderItems.length > 0 ? firstItemIndex : 0;
  const previousFirstIndex = useRef(firstIndex);
  // No capture here: React runs layout-effect cleanups after the host DOM has
  // mutated, so a capture would record the post-prepend geometry. The anchor
  // from the last scroll/input event is the pre-prepend reading point.
  useLayoutEffect(() => {
    const previous = previousFirstIndex.current;
    previousFirstIndex.current = firstIndex;
    if (firstIndex < previous && restoreSettled && !isFollowingRef.current()) holdAnchor();
  }, [firstIndex, holdAnchor, restoreSettled]);
  const tailItem = renderItems[renderItems.length - 1];
  const [atBottom, setAtBottom] = useState(false);
  const tailRendersCards = tailItem?.kind === "live" || (tailItem?.kind === "message" && tailItem.message.role === "assistant" && !tailItem.message.decision_request && !tailItem.message.decision_requests?.length && !tailItem.message.scheduled_wakeup && !["wakeup", "continuation_summary", "compaction_summary", "compact_notice", "model_change_notice"].includes(tailItem.message.message_kind ?? ""));
  const trailingWakeupIds = active && atBottom && tailRendersCards && tailItem?.taskId
    ? (wakeupsBySourceTask.get(tailItem.taskId) ?? []).filter((w) => w.status === "active").map((w) => w.id).join(",")
    : "";
  useEffect(() => {
    onTrailingWakeupsChange?.(trailingWakeupIds ? trailingWakeupIds.split(",") : []);
  }, [onTrailingWakeupsChange, trailingWakeupIds]);
  useEffect(() => () => onTrailingWakeupsChange?.([]), [onTrailingWakeupsChange]);
  const liveEndKey = tailItem?.key ?? null;
  // Changes when the last row is new or a live reply streamed more output.
  const tailKey = tailItem
    ? `${tailItem.key}:${tailItem.kind === "live" ? (liveTaskMessages?.length ?? 0) : "persisted"}`
    : null;
  const jumpToLiveEnd = useJumpToLiveEnd(scrollContainerEl, pinToLiveEnd, {
    enabled: active && hasReachedLiveEnd,
    tailKey,
    tailIsReply: tailItem?.kind === "live" || tailItem?.message.role === "assistant",
  });
  const firstItem = renderItems[0];
  const firstMessageId = firstItem?.kind === "message" ? firstItem.message.id : null;

  // Land on the first unread reply when the DM opens with unread replies. It
  // scrolls once, after older pages were fetched far enough to hold the cursor;
  // an explicit jump (a search hit, an annotation) wins over it.
  const [lastReadLanded, setLastReadLanded] = useState(false);
  const lastReadSettledRef = useRef(false);
  const [lastReadAim, setLastReadAim] = useState<{ id: string } | null>(null);
  const scrollToLastRead = useCallback(() => {
    if (firstUnreadIndex < 0) return;
    disengage();
    virtuosoRef.current?.scrollToIndex({
      index: firstUnreadIndex,
      align: "start",
      offset: LAST_READ_SCROLL_OFFSET,
      behavior: "auto",
    });
  }, [firstUnreadIndex, disengage]);
  useEffect(() => {
    if (!entryLastReadAt || lastReadSettledRef.current || !scrollContainerEl) return;
    if (jumpToMessageId) {
      lastReadSettledRef.current = true;
      return;
    }
    if (lastReadBoundaryPending) {
      if (!isFetchingOlderMessages) onLoadOlderMessages?.();
      return;
    }
    // Answered before landing, or no unread reply is left in the history.
    lastReadSettledRef.current = true;
    if (!firstUnreadId) return;
    scrollToLastRead();
    setJumped(true);
    setLastReadLanded(true);
    setLastReadAim({ id: firstUnreadId });
  }, [entryLastReadAt, scrollContainerEl, jumpToMessageId, lastReadBoundaryPending, isFetchingOlderMessages, onLoadOlderMessages, firstUnreadId, scrollToLastRead]);
  // Virtuoso moves rows as it measures them: re-aim until the row sits at the
  // top, for a short window, and give up the moment the reader scrolls.
  useEffect(() => {
    if (!lastReadAim || !scrollContainerEl) return;
    let frame = 0;
    let cancelled = false;
    const stop = () => {
      cancelled = true;
      cancelAnimationFrame(frame);
    };
    const deadline = performance.now() + JUMP_AIM_MS;
    const aim = () => {
      if (cancelled || performance.now() > deadline) return;
      const row = scrollContainerEl.querySelector(`[data-message-id="${CSS.escape(lastReadAim.id)}"]`);
      const view = scrollContainerEl.getBoundingClientRect();
      const rect = row?.getBoundingClientRect();
      const placed =
        !!rect && rect.height > 0 && rect.top >= view.top - 2 && (rect.top <= view.top + 120 || rect.bottom <= view.bottom);
      if (!placed) scrollToLastRead();
      frame = requestAnimationFrame(aim);
    };
    frame = requestAnimationFrame(aim);
    const events = ["wheel", "touchstart", "keydown"] as const;
    for (const e of events) scrollContainerEl.addEventListener(e, stop, { passive: true });
    return () => {
      stop();
      for (const e of events) scrollContainerEl.removeEventListener(e, stop);
    };
  }, [lastReadAim, scrollContainerEl, scrollToLastRead]);
  // Where the divider is relative to the viewport. Virtuoso mounts only the
  // rows near it, so a divider that is not mounted is placed by the visible range.
  const [lastReadSide, setLastReadSide] = useState<"above" | "below" | null>(null);
  const visibleRangeRef = useRef<{ startIndex: number } | null>(null);
  const updateLastReadSide = useCallback(() => {
    const scroller = scrollRef.current;
    if (!scroller || firstUnreadIndex < 0) return setLastReadSide(null);
    const divider = scroller.querySelector("[data-last-read-divider]");
    if (divider) {
      const view = scroller.getBoundingClientRect();
      const rect = divider.getBoundingClientRect();
      return setLastReadSide(rect.bottom <= view.top ? "above" : rect.top >= view.bottom ? "below" : null);
    }
    const range = visibleRangeRef.current;
    if (!range) return setLastReadSide(null);
    setLastReadSide(firstIndex + firstUnreadIndex < range.startIndex ? "above" : "below");
  }, [firstUnreadIndex, firstIndex]);
  useEffect(() => {
    updateLastReadSide();
    if (!scrollContainerEl || firstUnreadIndex < 0) return;
    let frame = 0;
    const onScroll = () => {
      if (frame) return;
      frame = requestAnimationFrame(() => {
        frame = 0;
        updateLastReadSide();
      });
    };
    scrollContainerEl.addEventListener("scroll", onScroll, { passive: true });
    return () => {
      cancelAnimationFrame(frame);
      scrollContainerEl.removeEventListener("scroll", onScroll);
    };
  }, [scrollContainerEl, firstUnreadIndex, updateLastReadSide, renderItems]);
  const showJumpToLastRead = lastReadLanded && firstUnreadIndex >= 0 && lastReadSide !== null;
  const jumpToLastRead = useCallback(() => {
    scrollToLastRead();
    if (firstUnreadId) setLastReadAim({ id: firstUnreadId });
  }, [scrollToLastRead, firstUnreadId]);

  // Reading-position restore. The saved anchor is read once, at mount: it is the
  // position this list was left at, and the list is remounted per session. It
  // only applies when the reader was NOT at the live end and the anchor message
  // is loaded; every other case opens at the newest message as before.
  const anchorKey = sessionId ? chatAnchorKey(sessionId) : null;
  const savedAnchorRaw = useRestoredViewState(anchorKey ?? "");
  const bindViewStateWriter = useBindViewStateWriter();
  const savedAtMount = useRef(savedAnchorRaw);
  const resolveRestore = () => {
    const saved = anchorKey && !entryLastReadAt ? parseChatAnchor(savedAtMount.current) : null;
    if (!saved || saved.atLiveEnd) return null;
    const index = renderItems.findIndex(
      (item) => item.kind === "message" && item.message.id === saved.itemId,
    );
    return index >= 0 ? { index, itemId: saved.itemId, offsetInItemPx: saved.offsetInItemPx } : null;
  };
  const [restore, setRestore] = useState(resolveRestore);
  // A DM opened with unread replies starts at the first of them, not at the
  // newest message or the saved position. Known at mount when its page is loaded;
  // otherwise the landing effect below scrolls to it once it is.
  const [unreadStart] = useState(() => (firstUnreadIndex >= 0 ? firstUnreadIndex : null));
  // Messages that load after the first render find Virtuoso already mounted on
  // an empty list: its initial index is spent, so scroll to the anchor once.
  const restoreResolved = useRef(renderItems.length > 0);
  useEffect(() => {
    if (restoreResolved.current || renderItems.length === 0) return;
    restoreResolved.current = true;
    const late = resolveRestore();
    if (!late) return;
    setRestore(late);
    virtuosoRef.current?.scrollToIndex({ index: late.index, align: "start", offset: late.offsetInItemPx });
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once, when the list first has rows
  }, [renderItems.length]);
  const restoring = restore !== null;
  // A restore that never lands (row not rendered, no measurement) must not
  // stop the position from being saved for good.
  useEffect(() => {
    if (!restoring) return;
    const timer = setTimeout(() => {
      restoreTarget.current = null;
      setRestoreSettled(true);
    }, RESTORE_SETTLE_MS);
    return () => clearTimeout(timer);
  }, [restoring]);
  // The restored list is shown where it opened, and must not be pulled to the
  // newest message until the reader scrolls back down to it.
  const disengageRef = useRef(disengage);
  disengageRef.current = disengage;
  useEffect(() => {
    if (restoring) disengageRef.current();
  }, [restoring, scrollContainerEl]);
  // A restored reader may be still after Back: the saved position is the reading
  // anchor from the first frame, so growth above is corrected without input (CHE-4638).
  if (restore && restoreUntil.current === 0) {
    restoreUntil.current = Date.now() + RESTORE_SETTLE_MS;
    restoreTarget.current = { id: restore.itemId, top: -restore.offsetInItemPx };
  }

  // Until the list has landed, the range Virtuoso reports is not the reader's
  // position (it is on its way to the newest message), so nothing is recorded.
  const anchorReady = (restoring && restoreSettled) || jumped || hasReachedLiveEnd;
  const atBottomRef = useRef(!restoring);
  const lastAnchorRef = useRef<ChatAnchor | null>(null);
  // The in-memory anchor is current on every call; the persisted copy goes to the
  // platform (desktop: tab store → JSON of all tabs) at most once per
  // ANCHOR_PERSIST_MS — leading edge, then a trailing write — and is flushed on
  // unmount and pagehide so the last position is never lost (CHE-3234).
  // Each pending write carries a writer pinned to the tab and route it was
  // scrolled on, so a flush after the view left (tab switch, navigation) still
  // lands on the right entry.
  const pendingAnchorWrite = useRef<{
    key: string;
    value: string;
    write: (key: string, value: string | undefined) => void;
  } | null>(null);
  const lastAnchorWriteAt = useRef(0);
  const anchorWriteTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const bindViewStateWriterRef = useRef(bindViewStateWriter);
  bindViewStateWriterRef.current = bindViewStateWriter;
  const flushAnchor = useCallback(() => {
    if (anchorWriteTimer.current) clearTimeout(anchorWriteTimer.current);
    anchorWriteTimer.current = null;
    const pending = pendingAnchorWrite.current;
    if (!pending) return;
    pendingAnchorWrite.current = null;
    lastAnchorWriteAt.current = Date.now();
    pending.write(pending.key, pending.value);
  }, []);
  const saveAnchor = useCallback(
    (anchor: ChatAnchor, write = bindViewStateWriterRef.current()) => {
      lastAnchorRef.current = anchor;
      if (!anchorKey) return;
      pendingAnchorWrite.current = {
        key: anchorKey,
        value: serializeChatAnchor(anchor),
        write,
      };
      const wait = ANCHOR_PERSIST_MS - (Date.now() - lastAnchorWriteAt.current);
      if (wait <= 0) flushAnchor();
      else anchorWriteTimer.current ??= setTimeout(flushAnchor, wait);
    },
    [anchorKey, flushAnchor],
  );
  // Runs the measurement a queued scroll frame would have run. Set by the scroll
  // effect below; a layout effect so unmount drains it while the rows are attached.
  const drainScrollFrameRef = useRef<() => void>(() => {});
  useLayoutEffect(() => {
    const flushNow = () => {
      drainScrollFrameRef.current();
      flushAnchor();
    };
    window.addEventListener("pagehide", flushNow);
    return () => {
      window.removeEventListener("pagehide", flushNow);
      flushNow();
    };
  }, [flushAnchor]);
  const measureOffset = useCallback(
    (messageId: string) => {
      const row = scrollContainerEl?.querySelector(`[data-message-id="${CSS.escape(messageId)}"]`);
      return row && scrollContainerEl
        ? Math.max(0, Math.round(scrollContainerEl.getBoundingClientRect().top - row.getBoundingClientRect().top))
        : 0;
    },
    [scrollContainerEl],
  );
  const onRangeChanged = useCallback(
    ({ startIndex }: { startIndex: number }) => {
      visibleRangeRef.current = { startIndex };
      updateLastReadSide();
      if (!anchorReady || !scrollContainerEl) return;
      const item = renderItems[startIndex - firstIndex];
      if (item?.kind !== "message") return;
      saveAnchor({ itemId: item.message.id, offsetInItemPx: measureOffset(item.message.id), atLiveEnd: atBottomRef.current });
    },
    [anchorReady, scrollContainerEl, renderItems, firstIndex, saveAnchor, measureOffset, updateLastReadSide],
  );
  // Scrolling inside a tall reply moves the offset without changing the range
  // endpoints, so Virtuoso reports nothing. Re-measure the recorded item.
  useEffect(() => {
    if (!anchorReady || !scrollContainerEl) return;
    // Measure once per frame, not once per scroll event.
    let frame = 0;
    // Bound when the frame is queued: a frame drained after navigation already
    // moved the tab's route must still file under the route it was scrolled on.
    let frameWriter = bindViewStateWriterRef.current();
    const measure = () => {
      frame = 0;
      const last = lastAnchorRef.current;
      if (last) saveAnchor({ ...last, offsetInItemPx: measureOffset(last.itemId) }, frameWriter);
    };
    const onScroll = () => {
      if (frame) return;
      frameWriter = bindViewStateWriterRef.current();
      frame = requestAnimationFrame(measure);
    };
    // A queued frame holds the reader's final offset: run it now rather than drop it.
    const drain = () => {
      if (!frame) return;
      cancelAnimationFrame(frame);
      measure();
    };
    drainScrollFrameRef.current = drain;
    scrollContainerEl.addEventListener("scroll", onScroll, { passive: true });
    return () => {
      scrollContainerEl.removeEventListener("scroll", onScroll);
      drain();
      if (drainScrollFrameRef.current === drain) drainScrollFrameRef.current = () => {};
    };
  }, [anchorReady, scrollContainerEl, saveAnchor, measureOffset]);
  const onAtBottomStateChange = useCallback(
    (atBottom: boolean) => {
      atBottomRef.current = atBottom;
      setAtBottom(atBottom);
      if (!anchorReady || !lastAnchorRef.current) return;
      saveAnchor({ ...lastAnchorRef.current, atLiveEnd: atBottom });
      flushAnchor(); // a rare transition, not scroll spam: persist now
    },
    [anchorReady, saveAnchor, flushAnchor],
  );

  const forkSource = forkedFromSessionId && sessions
    ? sessions.find((s) => s.id === forkedFromSessionId) ?? null
    : undefined;
  const { before: forksBeforeFirst, after: forksByMessageId } = useMemo(
    () => forkChildrenByMessage(
      messages.filter((m) => m.message_kind !== "onboarding_kickoff"),
      sessionId && sessions ? sessions.filter((s) => s.forked_from_session_id === sessionId) : [],
    ),
    [messages, sessionId, sessions],
  );
  // Idle hint until a user message follows the fork point. A fork point that
  // is not loaded sits above everything loaded, so all loaded rows follow it.
  const forkPointIndex = forkLastMessageId ? messages.findIndex((m) => m.id === forkLastMessageId) : -1;
  const showForkHint = !!forkLastMessageId
    && !messages.slice(forkPointIndex + 1).some((m) => m.role === "user");

  // Earlier DMs sit above the oldest loaded message, like the link to them.
  const predecessors = useMemo(
    () => (!hasOlderMessages && continuedFromSessionId && sessions
      ? predecessorChain(sessions, continuedFromSessionId)
      : []),
    [hasOlderMessages, sessions, continuedFromSessionId],
  );

  // Per row, from the data: Virtuoso mounts only the visible window.
  const mentionsViewer = useMentionsViewer();
  const selfMentionFlags = useMemo(
    () => renderItems.map((item) => item.kind === "message" && mentionsViewer(item.message.content)),
    [renderItems, mentionsViewer],
  );
  const jumpToSelfMention = useCallback(
    (index: number) => virtuosoRef.current?.scrollToIndex({ index, align: "start", offset: -16 }),
    [],
  );

  const wakeupAgentByTask = useMemo(() => {
    const byTask = new Map<string, string>();
    for (const m of messages) {
      if (m.scheduled_wakeup && m.task_id) byTask.set(m.task_id, m.scheduled_wakeup.agent_id);
    }
    return byTask;
  }, [messages]);

  const listContext: ChatListContext = {
    hasOlderMessages,
    isFetchingOlderMessages,
    continuedFromSessionId: hasOlderMessages ? null : continuedFromSessionId,
    predecessors,
    continuationSummary,
    onQuoteMessage,
    continuedIntoSessionId,
    showForkHint,
    showStatusPill,
    pendingTask,
    liveTaskMessages,
    availability,
    wakeupAgentByTask,
    hasLive,
  };

  // Every previewable file in this session, in message order, so opening one
  // lets the reader page through the rest (MUL-5752). Built from the message
  // data, not from what Virtuoso currently has mounted.
  //
  // Persisted messages only: a task transcript's own attachments live behind a
  // separate query and its blocks are collapsed by default, so a file in there
  // keeps its standalone preview instead of entering a sequence the reader
  // can't see the rest of.
  const previewSequence = useMemo(
    () =>
      collectPreviewSequence(
        messages.map((message) => ({
          content: message.content,
          attachments: message.attachments,
        })),
      ),
    [messages],
  );

  return (
    <MediaSourceProvider source={sessionId ? { type: "chats", id: sessionId } : null}>
    <PreviewSequenceProvider items={previewSequence}>
    {/* Positioning box for the floating "Jump to latest" button, so it stays
     *  pinned above the composer instead of scrolling with the rows. */}
    <div className="relative flex min-h-0 flex-1 flex-col">
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
    <div
      ref={setScrollContainerRef}
      data-tab-scroll-root
      data-chat-enter-transition={playedTransition ?? undefined}
      style={{ ...fadeStyle, overflowAnchor: "none" }}
      // The gutter lives on the scroll container, so it applies once to the
      // whole list — rows, header, footer — and the scrollbar still rides the
      // surface edge rather than being inset with the text.
      // Hidden until Virtuoso has actually landed on the newest message. The
      // container paints nothing for that whole window anyway — the rows are
      // not measured yet — so this costs no visible time and spares the
      // reader a frame of the wrong messages (see stick-to-bottom.ts).
      className={cn("flex-1 overflow-y-auto", CHAT_GUTTER, !hasReachedLiveEnd && !jumped && !restoring && "invisible", enterClass)}
    >
      {/* Already inside the gutter + column, so this pre-mount frame renders the
       *  skeleton BODY rather than <ChatMessageSkeleton>, which brings its own
       *  wrapper for use as a standalone sibling of the list. */}
      {!scrollContainerEl ? (
        <div className={cn(CHAT_COLUMN, "pt-4")}>
          <ChatSkeletonBody />
        </div>
      ) : (
      // Chat scrolls inside its own element, so rich blocks must measure
      // "near-viewport" against that element rather than the browser viewport —
      // otherwise a diagram only starts loading once it is already on screen.
      <RichContentScrollRootProvider scrollRoot={scrollContainerEl}>
      <Virtuoso
        ref={virtuosoRef}
        customScrollParent={scrollContainerEl}
        data={renderItems}
        firstItemIndex={firstIndex}
        // Open pinned to the newest message. The list is remounted per session
        // (`key={activeSessionId}` upstream), so this initial position is
        // re-applied on every session switch. Without it a fresh Virtuoso
        // renders from the top and the only thing that can scroll it down is
        // `followOutput`, which reacts to post-mount data growth — leaving the
        // landing spot racy: cached sessions resolve synchronously and stick at
        // the top, while fetched ones sometimes catch a growth tick and land at
        // the bottom. `align: "end"` bottom-aligns even a last message taller
        // than the viewport, so switching sessions always shows the latest reply.
        initialTopMostItemIndex={
          unreadStart !== null
            ? { index: unreadStart, align: "start", offset: LAST_READ_SCROLL_OFFSET }
            : restore
              ? { index: restore.index, align: "start", offset: restore.offsetInItemPx }
              : { index: "LAST", align: "end" }
        }
        rangeChanged={onRangeChanged}
        atBottomStateChange={onAtBottomStateChange}
        increaseViewportBy={{ top: 400, bottom: 600 }}
        atBottomThreshold={FOLLOW_EDGE_THRESHOLD}
        // Follow rapid streamed output only while Virtuoso says the reader is
        // at the live end. An in-flight smooth animation temporarily reports
        // "not at bottom" on the next append and permanently drops the follow
        // (#6697), so live growth must use an immediate scroll. `isFollowing`
        // narrows this further: the reader may have scrolled away by input the
        // 120px `atBottom` band forgives (see stick-to-bottom.ts).
        followOutput={(atBottom) =>
          !isFetchingOlderMessages && atBottom && isFollowing() ? "auto" : false
        }
        // `followOutput` never fires for a single row growing mid-stream, so
        // content resizes route to the bottom-stick through Virtuoso's own
        // height signal instead.
        totalListHeightChanged={onContentHeightChanged}
        startReached={() => {
          if (hasOlderMessages && !isFetchingOlderMessages) {
            onLoadOlderMessages?.();
          }
        }}
        computeItemKey={(_, item) => item.key}
        context={listContext}
        components={LIST_COMPONENTS}
        itemContent={(_, item) => (
          <div
            ref={observeRow}
            className={cn(
              CHAT_COLUMN,
              "py-2 transition-colors duration-700",
              item.kind === "message" && item.message.id === flashId && "bg-primary/10",
            )}
            {...(item.kind === "message" ? { "data-message-id": item.message.id } : {})}
            {...(item.kind === "message" && item.message.id === flashId ? { "data-flash": "" } : {})}
            data-mc="chat-message"
            data-role={item.kind === "live" ? "assistant" : item.message.role}
            {...(item.key === liveEndKey ? { [LIVE_END_ROW_ATTR]: "" } : {})}
          >
            {item.kind === "message" && item.message.id === firstMessageId && forksBeforeFirst.map((child) => (
              <ForkedIntoAnnouncement key={child.id} child={child} />
            ))}
            {item.kind === "message" && item.dayStart && (
              <div data-day-separator="" className="mb-3 flex justify-center">
                <span className="rounded-full bg-muted px-2.5 py-0.5 text-caption text-muted-foreground">
                  {formatDayLabel(item.message.created_at)}
                </span>
              </div>
            )}
            {item.kind === "message" && item.message.id === firstUnreadId && <LastReadDivider />}
            <MessageBubble
              item={item}
              isPending={!!pendingTaskId && item.taskId === pendingTaskId}
              wakeupAgentId={item.taskId ? wakeupAgentByTask.get(item.taskId) : undefined}
              transformContent={transformContent}
              onJumpToMessage={jumpToLoadedMessage}
              onQuickAction={onQuickAction}
              onEditQuickAction={onEditQuickAction}
              quickActionsDisabled={quickActionsDisabled}
              onRegenerateQuickActions={onRegenerateQuickActions}
              latestAssistantMessageId={latestAssistantMessageId}
              quickActionsPendingMessageId={quickActionsPendingMessageId}
              starterCardsMessageId={starterCardsMessageId}
              wakeup={item.kind === "message" && item.message.wakeup_id
                ? wakeupById.get(item.message.wakeup_id)
                : undefined}
              createdWakeups={item.taskId ? wakeupsBySourceTask.get(item.taskId) : undefined}
            />
            {forkedFromSessionId && item.kind === "message" && item.message.id === forkLastMessageId && (
              <ForkDivider sourceId={forkedFromSessionId} source={forkSource} copiedCount={forkMessageCount} />
            )}
            {item.kind === "message" && forksByMessageId.get(item.message.id)?.map((child) => (
              <ForkedIntoAnnouncement key={child.id} child={child} />
            ))}
          </div>
        )}
      />
      </RichContentScrollRootProvider>
      )}
    </div>
    </div>
    <NextSelfMention
      scrollEl={scrollContainerEl}
      enabled={active}
      flags={selfMentionFlags}
      firstItemIndex={firstIndex}
      onJump={jumpToSelfMention}
      positionClassName="absolute bottom-4 right-6 z-20"
    />
    <div className="pointer-events-none absolute inset-x-0 top-3 z-10 flex justify-center">
      <AnimatePresence initial={false}>
        {showJumpToLastRead && lastReadSide && (
          <JumpToLastReadButton key="jump-to-last-read" direction={lastReadSide} onClick={jumpToLastRead} />
        )}
      </AnimatePresence>
    </div>
    <div className="pointer-events-none absolute inset-x-0 bottom-3 z-10 flex justify-center">
      <AnimatePresence initial={false}>
        {jumpToLiveEnd.visible && (
          <JumpToLiveEndButton
            key="jump-to-live-end"
            hasNewReply={jumpToLiveEnd.hasNewReply}
            onClick={jumpToLiveEnd.jump}
          />
        )}
      </AnimatePresence>
    </div>
    </div>
    </PreviewSequenceProvider>
    </MediaSourceProvider>
  );
}

/**
 * Placeholder shown while `chat_message` for a session is being fetched
 * (initial refresh, or switching to an un-cached session). Shape roughly
 * mirrors an assistant → user → assistant exchange so the window doesn't
 * shift under the user when real messages arrive.
 */
export function ChatMessageSkeleton() {
  return (
    <div className={cn("flex-1 overflow-hidden", CHAT_GUTTER)}>
      <div className={cn(CHAT_COLUMN, "py-4")}>
        <ChatSkeletonBody />
      </div>
    </div>
  );
}

// The rows themselves, so the list's pre-mount frame can drop them straight
// into the gutter + column it already established.
function ChatSkeletonBody() {
  return (
    <div className="space-y-5">
      <div className="space-y-2">
        <Skeleton className="h-3.5 w-3/4" />
        <Skeleton className="h-3.5 w-1/2" />
      </div>
      <div className="flex justify-end">
        <Skeleton className="h-8 w-48 rounded-2xl" />
      </div>
      <div className="space-y-2">
        <Skeleton className="h-3.5 w-2/3" />
        <Skeleton className="h-3.5 w-5/6" />
        <Skeleton className="h-3.5 w-1/3" />
      </div>
    </div>
  );
}

// ─── Message bubbles ─────────────────────────────────────────────────────

// memo: every streamed task:message re-renders ChatMessageList, and with it
// every VISIBLE row via itemContent. Message objects are referentially
// stable for unchanged messages and isPending is a boolean, so a shallow
// memo skips reconciling rows the stream didn't touch — the persisted
// history stays inert while only the live footer updates.
const MessageBubble = memo(function MessageBubble({
  item,
  isPending,
  wakeupAgentId,
  transformContent,
  onJumpToMessage,
  onQuickAction,
  onEditQuickAction,
  quickActionsDisabled,
  onRegenerateQuickActions,
  latestAssistantMessageId,
  quickActionsPendingMessageId,
  starterCardsMessageId,
  wakeup,
  createdWakeups,
}: {
  item: ChatRenderItem;
  isPending: boolean;
  wakeupAgentId?: string;
  transformContent?: (content: string) => string;
  onJumpToMessage: (id: string) => void;
  onQuickAction?: (action: ChatQuickAction) => void | Promise<unknown>;
  onEditQuickAction?: (action: ChatQuickAction) => void;
  quickActionsDisabled: boolean;
  onRegenerateQuickActions?: (message: ChatMessage) => void | Promise<unknown>;
  latestAssistantMessageId: string | null;
  quickActionsPendingMessageId: string | null;
  starterCardsMessageId: string | null;
  /** The wakeup behind a wakeup turn's input row. */
  wakeup?: ChatWakeup;
  /** Wakeups this row's turn created. */
  createdWakeups?: ChatWakeup[];
}) {
  // The live row and the persisted assistant row both land here under one key,
  // and both render <AssistantMessage> — same component type, same position —
  // so React reconciles rather than remounts at task completion. The wakeup
  // cards follow it as a sibling in both forms for the same reason.
  if (item.kind === "live") {
    return (
      <>
        <WithWakeupRail agentId={wakeupAgentId}>
          <AssistantMessage
            taskId={item.taskId}
            interimSeqs={item.interimSeqs}
            isPending={isPending}
            transformContent={transformContent}
            onQuickAction={onQuickAction}
            quickActionsDisabled={quickActionsDisabled}
          />
        </WithWakeupRail>
        {createdWakeups && <ChatWakeupCards wakeups={createdWakeups} />}
      </>
    );
  }

  const { message } = item;

  if (message.decision_requests?.length) {
    return <div className="space-y-3">{message.decision_requests.map((card) => <DecisionWithdrawalCard key={card.id} card={card} />)}</div>;
  }

  if (message.decision_request) {
    return <DecisionRequestCard card={message.decision_request} />;
  }

  if (message.message_kind === "continuation_summary") {
    return <ContinuationSummary message={message} />;
  }

  // The agent-facing summary of a compaction: folded, with the open asks of the
  // message before it repeated underneath (CHE-4438).
  if (message.message_kind === "compaction_summary") {
    return <CompactionSummary message={message} openAsks={item.openAsks ?? []} onJump={onJumpToMessage} />;
  }

  // The server-authored reason for an automatic compaction (or its failure):
  // a muted note, not a reply from the agent.
  if (message.message_kind === "compact_notice") {
    return <CompactNotice message={message} />;
  }

  // The server-authored note that the runtime changed (or tried to change) the
  // serving model: a muted note, not a reply from the agent (CHE-10140).
  if (message.message_kind === "model_change_notice") {
    return (
      <p role="note" className="text-caption text-muted-foreground">
        {message.content}
      </p>
    );
  }

  // A wakeup turn's input is the runtime's, not something the person wrote.
  if (message.message_kind === "wakeup") {
    return <ChatWakeupDivider message={message} wakeup={wakeup} />;
  }

  // Older messages may have only the legacy structured wakeup.
  if (message.scheduled_wakeup) {
    return <WakeupEventRow wakeup={message.scheduled_wakeup} />;
  }

  if (message.role === "user") {
    // Without structured wakeup data (malformed or older server) the model-facing
    // header is still dropped; the instruction shows as an ordinary bubble.
    const userContent = stripWakeupHeader(message.content);
    const chosenOption = message.decision_quotes?.find((quote) => quote.option_label)?.option_label;
    const asChoice = chosenOption !== undefined && noteAfterOption(userContent, chosenOption) !== undefined;
    return (
      <div className="flex flex-col items-end">
        <div
          data-testid="chat-user-message"
          data-mc="chat-bubble"
          className="rounded-2xl bg-muted px-3.5 py-2 text-body max-w-[80%] break-words"
        >
          {/* User messages are authored as markdown in ContentEditor, so they
           * render through the SAME RichContent as assistant replies and as
           * Issue/Comment — a Mermaid fence a user pastes is a diagram here
           * too. `compact` trims the leading/trailing block margins so a
           * single-line bubble stays as tight as the plain-text version. */}
          {asChoice ? (
            <DecisionAnswerContent content={userContent} optionLabel={chosenOption} />
          ) : (
            <RichContent
              content={userContent}
              attachments={message.attachments}
              density="compact"
              phase="settled"
            />
          )}
          <AttachmentList
            attachments={message.attachments}
            content={userContent}
            className="mt-1.5"
          />
        </div>
        <MessageTime iso={message.created_at} className="mt-0.5 block text-right" />
        {message.supplement ? <ChatSupplementStatus supplement={message.supplement} /> : null}
        {message.decision_quotes?.map((card) => (
          <DecisionDmCard key={card.answer_id} card={card} />
        ))}
      </div>
    );
  }

  return (
    <>
      <WithWakeupRail agentId={wakeupAgentId}>
        <AssistantMessage
          taskId={message.task_id ?? null}
          hideSteps={item.carriedReply}
          interimSeqs={item.interimSeqs}
          message={message}
          isPending={isPending}
          transformContent={transformContent}
          onQuickAction={onQuickAction}
          onEditQuickAction={onEditQuickAction}
          quickActionsDisabled={quickActionsDisabled}
          onRegenerateQuickActions={onRegenerateQuickActions}
          canRegenerateQuickActions={message.id === latestAssistantMessageId}
          quickActionsPending={quickActionsPendingMessageId === message.id}
          showStarterCards={message.id === starterCardsMessageId}
        />
      </WithWakeupRail>
      {createdWakeups && <ChatWakeupCards wakeups={createdWakeups} />}
    </>
  );
});

/**
 * The compaction point: a full-width divider (old session above, new below),
 * then the server's muted note. The token count comes from the notice text
 * ("... at 213k tokens ..."); without it the divider shows the time only.
 */
function CompactNotice({ message }: { message: ChatMessage }) {
  const { t } = useT("chat");
  // The same kind carries preset replies and failure notes; only a compaction gets the divider.
  const compacted = /^(?:Auto-)?[Cc]ompacted/.test(message.content);
  const time = formatTimeWithZone(message.created_at);
  const tokens = /\bat (\d+k) tokens/.exec(message.content)?.[1];
  const label = tokens
    ? t(($) => $.message_list.compaction_divider, { time, tokens })
    : t(($) => $.message_list.compaction_divider_no_tokens, { time });
  return (
    <div className="space-y-1">
      {compacted && (
        <div role="separator" className="flex w-full items-center gap-3 text-caption text-muted-foreground">
          <span className="h-px flex-1 bg-border" />
          <span>{label}</span>
          <span className="h-px flex-1 bg-border" />
        </div>
      )}
      <p role="note" className="text-caption text-muted-foreground">
        {message.content}
      </p>
    </div>
  );
}

function CompactionSummary({
  message,
  openAsks,
  onJump,
}: {
  message: ChatMessage;
  openAsks: OpenAsk[];
  onJump: (id: string) => void;
}) {
  const { t } = useT("chat");
  const [open, setOpen] = useState(false);
  const words = message.content.trim().split(/\s+/).filter(Boolean).length;
  const toggle = t(($) => (open ? $.message_list.compaction_summary_hide : $.message_list.compaction_summary_show));
  return (
    <div className="space-y-1">
      <Collapsible open={open} onOpenChange={setOpen}>
        <CollapsibleTrigger className="flex items-center gap-1 text-caption text-muted-foreground hover:text-foreground transition-colors">
          {open ? <ChevronDown className="size-3" /> : <ChevronRight className="size-3" />}
          {t(($) => $.message_list.compaction_summary, { count: words })} · {toggle}
        </CollapsibleTrigger>
        <CollapsibleContent>
          <AnnotatableAnswer messageId={message.id}>
            <RichContent content={message.content} attachments={message.attachments} density="compact" />
          </AnnotatableAnswer>
        </CollapsibleContent>
      </Collapsible>
      {/* Slot: CHE-4447 adds "Decisions in this DM" here, under the folded summary. */}
      {openAsks.map((ask) => (
        <button
          key={`${ask.messageId}:${ask.ask}`}
          type="button"
          onClick={() => onJump(ask.messageId)}
          className="block text-left text-body underline-offset-2 hover:underline"
        >
          {t(($) => $.message_list.compaction_open_question, { ask: ask.ask })}
        </button>
      ))}
    </div>
  );
}

function ContinuationSummary({ message }: { message: ChatMessage }) {
  const { t } = useT("chat");
  const [open, setOpen] = useState(false);
  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <CollapsibleTrigger className="flex items-center gap-1 text-caption text-muted-foreground hover:text-foreground transition-colors">
        {open ? <ChevronDown className="size-3" /> : <ChevronRight className="size-3" />}
        {t(($) => $.message_list.continuation_summary)}
      </CollapsibleTrigger>
      <CollapsibleContent>
        <AnnotatableAnswer messageId={message.id}>
          <RichContent content={message.content} attachments={message.attachments} density="compact" />
        </AnnotatableAnswer>
      </CollapsibleContent>
    </Collapsible>
  );
}

/**
 * Assistant turn body — renders BOTH the in-flight (live) and the persisted
 * form of one task (MUL-4922).
 *
 * `message` is undefined while the task streams and becomes the persisted
 * `chat_message` when it lands. Both forms are rendered by this one component,
 * mounted under one stable row key (`task:<taskId>`), so the live → persisted
 * handoff is a prop change rather than an unmount: the RichContent subtree and
 * any Mermaid diagram / HTML iframe inside it stay mounted, keep their pan-zoom
 * state, and never re-run their expensive render. Before this, the live
 * timeline lived in Virtuoso's Footer and the persisted row keyed on
 * `message.id`, so every completed task tore down and rebuilt its diagrams.
 *
 * The timeline itself comes from `taskMessagesOptions(taskId)` in both forms —
 * the same cache entry useRealtimeSync seeds during execution — so no refetch
 * and no data discontinuity happens at the handoff either.
 */
function AssistantMessage({
  taskId,
  hideSteps = false,
  interimSeqs,
  message,
  isPending,
  transformContent,
  onQuickAction,
  onEditQuickAction,
  quickActionsDisabled,
  onRegenerateQuickActions,
  canRegenerateQuickActions = false,
  quickActionsPending = false,
  showStarterCards = false,
}: {
  taskId: string | null;
  /** Show only the reply text: the run's steps live in another DM. */
  hideSteps?: boolean;
  /** Text blocks already shown as their own persisted rows above this turn. */
  interimSeqs?: ReadonlySet<number>;
  message?: ChatMessage;
  isPending: boolean;
  transformContent?: (content: string) => string;
  onQuickAction?: (action: ChatQuickAction) => void | Promise<unknown>;
  onEditQuickAction?: (action: ChatQuickAction) => void;
  quickActionsDisabled: boolean;
  onRegenerateQuickActions?: (message: ChatMessage) => void | Promise<unknown>;
  canRegenerateQuickActions?: boolean;
  quickActionsPending?: boolean;
  /** This turn is Mika's onboarding opening — render starter cards, not chips. */
  showStarterCards?: boolean;
}) {
  const canFetchTaskMessages = isTaskMessageTaskId(taskId) && !hideSteps;

  // Use the shared taskMessagesOptions so this cache entry is the same one
  // seeded by useRealtimeSync during task execution — zero refetch when the
  // task finishes, since WS already populated it.
  const { data: taskMessages } = useQuery({
    ...taskMessagesOptions(taskId ?? ""),
    enabled: canFetchTaskMessages,
  });

  // Memoized on the cache array identity: mergeTaskMessagesBySeq preserves the
  // array reference when a duplicate event arrives, so this recomputes only
  // when a genuinely new message lands.
  const timeline: ChatTimelineItem[] = useMemo(
    () =>
      transformTimeline(
        buildTimeline(hideSteps ? [] : taskMessages ?? []).filter(
          (item) => !(item.type === "text" && interimSeqs?.has(item.seq)),
        ),
        transformContent,
      ),
    [taskMessages, transformContent, hideSteps, interimSeqs],
  );

  // Content is settled once the persisted message exists; until then text is
  // still arriving and a trailing fence may be half-written.
  const phase: "streaming" | "settled" = message ? "settled" : "streaming";

  // Failure bubble path: when the server's FailTask wrote a failure
  // chat_message (failure_reason set), render a destructive bubble with the
  // human-readable reason label + collapsible raw errMsg + the same timeline
  // so the user can see exactly where the run broke.
  if (message?.failure_reason) {
    return (
      <FailureBubble
        reason={message.failure_reason}
        rawError={message.content}
        timeline={timeline}
        elapsedMs={message.elapsed_ms}
        createdAt={message.created_at}
      />
    );
  }

  // no_response path (MUL-4351): the agent completed this direct-chat turn
  // without any text. Keep whatever tool/thinking timeline the run produced and
  // show a localized "no text reply" notice instead of an empty markdown block.
  const isNoResponse = message?.message_kind === "no_response";
  const settledContent = message
    ? canonicalAnswerText(message, transformContent)
    : undefined;
  // Empty persisted content is valid for attachment-only/no-response turns and
  // for legacy rows whose transcript is the only remaining text source. Only
  // a non-empty canonical answer replaces timeline text after settlement.
  const canonicalAnswer =
    !isNoResponse && settledContent?.trim() ? settledContent : undefined;

  return (
    <div className="w-full space-y-1.5">
      {timeline.length > 0 && (
        <TimelineView
          items={timeline}
          attachments={message?.attachments}
          phase={phase}
          isStreaming={!message}
          settledContent={canonicalAnswer}
          annotateMessageId={message?.id}
        />
      )}
      {isNoResponse ? (
        <NoResponseNotice />
      ) : message && timeline.length === 0 ? (
        <AnnotatableAnswer messageId={message.id}>
          <RichContent
            content={settledContent ?? message.content}
            attachments={message.attachments}
            density="compact"
            phase="settled"
            className="leading-relaxed"
          />
        </AnnotatableAnswer>
      ) : null}
      {message && (
        <>
          <AttachmentList
            attachments={message.attachments}
            content={settledContent ?? message.content}
          />
          <MessageFooter
            message={message}
            timeline={timeline}
            isPending={isPending}
            transformContent={transformContent}
          />
          {onQuickAction && showStarterCards ? (
            // The opening's starter cards own this turn's suggestion strip
            // (MUL-5765); the server skips chip generation for it.
            <OnboardingStarterCards
              onPick={onQuickAction}
              disabled={quickActionsDisabled || isPending}
            />
          ) : onQuickAction && (message.quick_actions?.length ?? 0) > 0 ? (
            <QuickActions
              actions={message.quick_actions ?? []}
              disabled={quickActionsDisabled || isPending}
              onSelect={onQuickAction}
              onEdit={onEditQuickAction}
              onRegenerate={
                onRegenerateQuickActions && canRegenerateQuickActions
                  ? () => onRegenerateQuickActions(message)
                  : undefined
              }
              pending={quickActionsPending}
            />
          ) : onQuickAction && quickActionsPending ? (
            <QuickActionsSkeleton />
          ) : null}
        </>
      )}
    </div>
  );
}

function transformTimeline(
  timeline: ChatTimelineItem[],
  transformContent?: (content: string) => string,
): ChatTimelineItem[] {
  return timeline.map((item) =>
    item.type === "text" && item.content
      ? {
          ...item,
          content: transformContent
            ? transformContent(stripChatQuickActionsProtocol(item.content))
            : stripChatQuickActionsProtocol(item.content),
        }
      : item,
  );
}

function QuickActions({
  actions,
  disabled,
  onSelect,
  onEdit,
  onRegenerate,
  pending = false,
}: {
  actions: ChatQuickAction[];
  disabled: boolean;
  onSelect: (action: ChatQuickAction) => void | Promise<unknown>;
  /** Absent where there is no composer to edit in. */
  onEdit?: (action: ChatQuickAction) => void;
  /** Present only on the session's latest turn — re-runs the suggestion pass. */
  onRegenerate?: () => void | Promise<unknown>;
  /**
   * The turn is awaiting a supplement (a refresh is in flight): its old pills
   * stay visible but inert, and the refresh icon spins until chat:quick_actions
   * lands. Distinct from the local `regenerating` guard, which only covers the
   * click → HTTP-ack window before the pending marker is observed.
   */
  pending?: boolean;
}) {
  const { t } = useT("chat");
  const [submitting, setSubmitting] = useState(false);
  const [regenerating, setRegenerating] = useState(false);
  // The pending marker is the single source of truth: chat:quick_actions clears
  // it on success, and useQuickActionsPendingTimeout clears it from the query
  // cache if no supplement ever arrives. So `pending` going false is what stops
  // the spinner — no component-local "expired" flag that only masks the UI while
  // the cache stays stuck (MUL-5149 review).
  const blocked = disabled || submitting || regenerating || pending;

  const handleSelect = async (action: ChatQuickAction) => {
    if (blocked) return;
    setSubmitting(true);
    try {
      await onSelect(action);
    } catch {
      // The send path owns user-facing error feedback and optimistic rollback.
      // Re-enable the chip so a transient failure can be retried.
    } finally {
      setSubmitting(false);
    }
  };

  const handleRegenerate = async () => {
    if (blocked || !onRegenerate) return;
    setRegenerating(true);
    try {
      await onRegenerate();
    } catch {
      // The caller's mutation rolls the pending marker back; surface a toast so
      // the silent re-enable isn't mistaken for "no suggestions this time".
      toast.error(t(($) => $.message_list.quick_actions_regenerate_failed));
    } finally {
      setRegenerating(false);
    }
  };

  const regenerateLabel = t(($) => $.message_list.quick_actions_regenerate);

  return (
    <div className="mt-2 border-t border-border/40 pt-2 animate-in fade-in slide-in-from-bottom-1 duration-300">
      <div
        className="flex flex-wrap items-center gap-2"
        aria-label={t(($) => $.message_list.quick_actions_aria)}
      >
        <QuickActionsHeading />
        {actions.slice(0, 3).map((action, index) => (
          <QuickActionChip
            key={`${action.label}-${index}`}
            action={action}
            disabled={blocked}
            onSend={() => void handleSelect(action)}
            onEdit={onEdit ? () => onEdit(action) : undefined}
          />
        ))}
        {onRegenerate ? (
          <Tooltip>
            <TooltipTrigger
              render={
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-xs"
                  className="shrink-0 text-faint-foreground hover:text-foreground"
                  disabled={blocked}
                  aria-label={regenerateLabel}
                  onClick={() => void handleRegenerate()}
                />
              }
            >
              <RotateCw
                aria-hidden="true"
                className={
                  pending || regenerating ? "animate-spin motion-reduce:animate-none" : undefined
                }
              />
            </TooltipTrigger>
            <TooltipContent side="top">{regenerateLabel}</TooltipContent>
          </Tooltip>
        ) : null}
      </div>
    </div>
  );
}

// The whole pill previews its hidden prompt on hover: clicking sends a message
// the user has never seen, in their name — the card flips that from
// commit-then-learn to learn-then-commit, and offers the same prompt as a
// starting draft. Edit and Send both act on the hidden prompt, not the label,
// so the user starts from exactly what a click would have sent. Shift-click
// edits without waiting for the card. A disabled pill takes no pointer events,
// so the card never opens while the row is inert.
function QuickActionChip({
  action,
  disabled,
  onSend,
  onEdit,
}: {
  action: ChatQuickAction;
  disabled: boolean;
  onSend: () => void;
  /** Absent where there is no composer to edit in. */
  onEdit?: () => void;
}) {
  const { t } = useT("chat");
  const [open, setOpen] = useState(false);

  const run = (act: () => void) => {
    setOpen(false);
    act();
  };

  return (
    <HoverCard open={open} onOpenChange={setOpen}>
      <HoverCardTrigger
        delay={500}
        render={
          <Button
            type="button"
            variant={action.primary ? "brandSubtle" : "outline"}
            size="sm"
            className="max-w-full px-3"
            disabled={disabled}
            onClick={(event) => run(event.shiftKey && onEdit ? onEdit : onSend)}
          />
        }
      >
        <span className="truncate">{action.label}</span>
        {action.primary ? <ArrowUpRight aria-hidden="true" /> : null}
      </HoverCardTrigger>
      <HoverCardContent side="top" align="start" sideOffset={8} className="w-80 p-0">
        <p className="max-h-60 overflow-y-auto px-3 pt-3 pb-2 text-label whitespace-pre-wrap break-words">
          {action.prompt}
        </p>
        <div className="flex justify-end gap-1.5 border-t border-border p-2">
          {onEdit ? (
            <Button type="button" variant="outline" size="sm" onClick={() => run(onEdit)}>
              <Pencil aria-hidden="true" />
              {t(($) => $.message_list.quick_actions_edit)}
            </Button>
          ) : null}
          <Button type="button" size="sm" disabled={disabled} onClick={() => run(onSend)}>
            {t(($) => $.message_list.quick_actions_send)}
            <ArrowUp aria-hidden="true" />
          </Button>
        </div>
      </HoverCardContent>
    </HoverCard>
  );
}

// Light inline prefix label for the follow-up pill row — the row sits below
// the reply footer ("Replied in Xs · time · Copy") behind a faint top border, so
// the pills read as a labelled next-steps strip, not part of the reply body.
// shrink-0 keeps the label whole at the row start when narrow widths wrap
// the pills.
function QuickActionsHeading() {
  const { t } = useT("chat");
  return (
    <span className="shrink-0 text-caption text-muted-foreground">
      {t(($) => $.message_list.quick_actions_heading)}
    </span>
  );
}

// Chip-shaped placeholders shown between chat:done (which declared a pending
// supplement) and chat:quick_actions. Widths are staggered so the row reads
// as "buttons coming", not a loading bar. aria-hidden: nothing actionable to
// announce yet.
function QuickActionsSkeleton() {
  // No local timeout: the shared pending marker drives visibility, and
  // useQuickActionsPendingTimeout clears it from the query cache if no
  // chat:quick_actions ever resolves it — so this unmounts on its own instead
  // of only hiding itself while the cache stays stuck (MUL-5149 review).
  return (
    <div className="mt-2 border-t border-border/40 pt-2 animate-in fade-in duration-300">
      <div className="flex flex-wrap items-center gap-2" aria-hidden="true">
        <QuickActionsHeading />
        <Skeleton className="h-7 w-24" />
        <Skeleton className="h-7 w-32" />
        <Skeleton className="h-7 w-28" />
      </div>
    </div>
  );
}

// Muted, localized notice shown in place of assistant text when a turn
// completed with no reply (message_kind === "no_response"). Explains the empty
// turn instead of rendering a blank bubble (MUL-4351).
function NoResponseNotice() {
  const { t } = useT("chat");
  return (
    <div className="text-body italic text-muted-foreground">
      {t(($) => $.message_list.no_response)}
    </div>
  );
}

// Inline footer row beneath the assistant reply: "Replied in 38s · 2:32 PM ·
// [Copy]". Action icons live here (not as a hover-floating overlay) so they're
// discoverable on first read and don't shift content. Buttons stay quiet
// (muted) until hover. Copy is suppressed during streaming because the
// final text is still being appended.
function MessageFooter({
  message,
  timeline,
  isPending,
  transformContent,
}: {
  message: ChatMessage;
  timeline: ChatTimelineItem[];
  isPending: boolean;
  transformContent?: (content: string) => string;
}) {
  // A no_response turn has nothing to copy, and its caption uses a neutral
  // "Finished in Xs" instead of "Replied in Xs" (MUL-4351).
  const isNoResponse = message.message_kind === "no_response";
  const copyContent = extractCopyText(message, timeline, transformContent);
  const showCopy = !isPending && !isNoResponse && copyContent.trim().length > 0;
  return (
    <div className="flex items-center gap-1.5">
      {message.elapsed_ms != null && (
        <ElapsedCaption
          variant={isNoResponse ? "finished" : "replied"}
          elapsedMs={message.elapsed_ms}
        />
      )}
      <MessageTime iso={message.created_at} />
      {showCopy && (
        <MessageCopyButton content={copyContent} />
      )}
    </div>
  );
}

// Send time in the browser's locale/zone; the full date + time is the native
// hover title.
function MessageTime({ iso, className }: { iso: string; className?: string }) {
  return (
    <time
      data-message-time=""
      dateTime={iso}
      title={formatMessageDateTime(iso)}
      className={cn("text-caption text-muted-foreground", className)}
    >
      {formatMessageTime(iso)}
    </time>
  );
}

function MessageCopyButton({
  content,
}: {
  content: string;
}) {
  const { t } = useT("chat");
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current) clearTimeout(timerRef.current);
    };
  }, []);

  const handleCopy = async () => {
    if (await copyText(content)) {
      setCopied(true);
      if (timerRef.current) clearTimeout(timerRef.current);
      timerRef.current = setTimeout(() => setCopied(false), 2000);
      toast.success(t(($) => $.message_list.copied_toast));
    } else {
      toast.error(t(($) => $.message_list.copy_failed_toast));
    }
  };
  return (
    <Tooltip>
      <TooltipTrigger
        render={
          <Button
            variant="ghost"
            size="icon-xs"
            className="text-faint-foreground hover:text-foreground"
            data-testid="assistant-message-copy"
            onClick={handleCopy}
            aria-label={t(($) => $.message_list.copy_action)}
          />
        }
      >
        <CopyCheckIcon copied={copied} />
      </TooltipTrigger>
      <TooltipContent side="top">
        {t(($) => $.message_list.copy_action)}
      </TooltipContent>
    </Tooltip>
  );
}

// Persisted "Replied in 38s · 2:32 PM" / "Failed after 12s · 2:32 PM" line
// under the assistant bubble. Reads `elapsed_ms` straight off the chat_message
// — server computes it once at task completion, so this caption is identical
// across reloads and devices; `timeLabel` is the pre-formatted wall-clock time
// derived from `created_at`. Skipped silently when null (legacy messages
// predating migration 063 + user messages).
function ElapsedCaption({
  variant,
  elapsedMs,
  timeLabel,
  className,
}: {
  variant: "replied" | "failed" | "finished";
  elapsedMs: number;
  timeLabel?: string;
  className?: string;
}) {
  const { t } = useT("chat");
  const elapsed = formatElapsedMs(elapsedMs);
  const text =
    variant === "replied"
      ? t(($) => $.message_list.replied_in, { elapsed })
      : variant === "finished"
        ? t(($) => $.message_list.finished_in, { elapsed })
        : t(($) => $.message_list.failed_after, { elapsed });
  return (
    <div className={cn("text-caption text-muted-foreground", className)}>
      {timeLabel ? `${text} · ${timeLabel}` : text}
    </div>
  );
}

function FailureBubble({
  reason,
  rawError,
  timeline,
  elapsedMs,
  createdAt,
}: {
  reason: string;
  rawError: string;
  timeline: ChatTimelineItem[];
  elapsedMs?: number | null;
  createdAt?: string;
}) {
  const { t } = useT("chat");
  const timeLabel = createdAt ? formatMessageTime(createdAt) : "";
  const [open, setOpen] = useState(false);
  // Chat gets its own friendly, reassuring copy per failure reason — plain
  // language + a "try again" nudge — instead of the terse developer labels
  // (`failureReasonLabel`) used on the agent-detail / execution-log surfaces.
  // The raw error stays tucked under the collapsible below for anyone who
  // wants the technical detail.
  //
  // Keyed by the raw wire value, not a closed enum — `failure_reason` is an
  // open string that grows as classifier rules land, same as
  // `failureReasonLabel`'s map. Deliberately partial: the taxonomy is larger
  // than the set worth writing distinct chat copy for, so an entry earns its
  // place only when it can say something the `agent_error` family line can't,
  // usually a different next step (re-auth, top up, check the network).
  //
  // Where this diverges from the operator surfaces: they fall back to the raw
  // wire value, which is machine-y but searchable. A chat bubble is read by
  // the person who just sent a message, so it degrades through
  // `resolveFailureReasonKey` to the family line and finally to friendly
  // generic copy. The raw error is still one click away under the collapsible.
  const chatFailureCopy: Record<string, string> = {
    agent_error: t(($) => $.message_list.failure.agent_error),
    timeout: t(($) => $.message_list.failure.timeout),
    codex_semantic_inactivity: t(($) => $.message_list.failure.codex_semantic_inactivity),
    runtime_offline: t(($) => $.message_list.failure.runtime_offline),
    runtime_access_denied: t(($) => $.message_list.failure.runtime_access_denied),
    runtime_access_revoked: t(($) => $.message_list.failure.runtime_access_revoked),
    runtime_recovery: t(($) => $.message_list.failure.runtime_recovery),
    manual: t(($) => $.message_list.failure.manual),
    cancelled: t(($) => $.message_list.failure.manual),
    skill_bundle_unavailable: t(($) => $.message_list.failure.skill_bundle_unavailable),
    runtime_cli_timeout: t(($) => $.message_list.failure.runtime_cli_timeout),
    environment_prepare_failed: t(($) => $.message_list.failure.environment_prepare_failed),
    local_directory_missing: t(($) => $.message_list.failure.local_directory_missing),
    "agent_error.provider_network": t(($) => $.message_list.failure.provider_network),
    "agent_error.provider_content_filter": t(($) => $.message_list.failure.provider_content_filter),
    "agent_error.provider_auth_or_access": t(($) => $.message_list.failure.provider_auth_or_access),
    "agent_error.model_not_found_or_unavailable": t(
      ($) => $.message_list.failure.model_not_found_or_unavailable,
    ),
    "agent_error.provider_quota_limit": t(($) => $.message_list.failure.provider_quota_limit),
    "agent_error.provider_capacity_or_rate_limit": t(
      ($) => $.message_list.failure.provider_capacity_or_rate_limit,
    ),
    "agent_error.context_overflow": t(($) => $.message_list.failure.context_overflow),
    "agent_error.runtime_missing_executable": t(
      ($) => $.message_list.failure.runtime_missing_executable,
    ),
    "agent_error.runtime_version_unsupported": t(
      ($) => $.message_list.failure.runtime_version_unsupported,
    ),
  };
  const copyKey = resolveFailureReasonKey(reason, chatFailureCopy);
  const label =
    (copyKey && chatFailureCopy[copyKey]) ??
    t(($) => $.message_list.failure.fallback);

  return (
    <div className="w-full space-y-1.5">
      {/* Failure read as an inline, low-key note — not a destructive
       *  alert. Intentionally borderless / no background tint: a chat
       *  failure is informational ("this didn't work"), not a system
       *  error. The icon + muted destructive text are signal enough,
       *  the rest stays in the normal reply rhythm. */}
      <div className="flex items-start gap-1.5 text-body">
        <AlertTriangle className="size-3.5 shrink-0 text-destructive mt-0.5" />
        <div className="flex-1 min-w-0">
          <div className="text-destructive">{label}</div>
          {rawError.trim() && (
            <Collapsible open={open} onOpenChange={setOpen}>
              <CollapsibleTrigger className="mt-0.5 flex items-center gap-1 text-caption text-muted-foreground hover:text-foreground transition-colors">
                <ChevronRight
                  className={cn(
                    "size-3 shrink-0 transition-transform duration-150 ease-ui-out motion-reduce:transition-none",
                    open && "rotate-90",
                  )}
                />
                <span>{t(($) => $.message_list.show_details)}</span>
              </CollapsibleTrigger>
              <CollapsibleContent>
                <pre className="mt-1 max-h-40 overflow-auto rounded-xs bg-muted/40 p-2 text-caption text-muted-foreground whitespace-pre-wrap break-all">
                  {rawError}
                </pre>
              </CollapsibleContent>
            </Collapsible>
          )}
        </div>
      </div>
      {timeline.length > 0 && <TimelineView items={timeline} />}
      {elapsedMs != null || timeLabel ? (
        elapsedMs != null ? (
          <ElapsedCaption variant="failed" elapsedMs={elapsedMs} timeLabel={timeLabel || undefined} />
        ) : (
          <div className="text-caption text-muted-foreground">{timeLabel}</div>
        )
      ) : null}
    </div>
  );
}

// ─── Timeline: outer process fold + answer (Conductor-style) ─────────────
//
// While streaming, splitTimeline (lib/copy-text.ts) carves the items into:
//   preface — text before the first thinking/tool item
//   middle  — first → last non-text item (inclusive, may sandwich text)
//   final   — text after the last non-text item
//
// Once settled, the persisted chat_message content is authoritative for the
// answer. Preface + middle remain in the process fold so intermediate narration
// is still inspectable; only trailing transcript text is replaced. Explicit
// process/answer keys preserve the trailing RichContent subtree when a live row
// becomes its persisted row (MUL-4922).

function TimelineView({
  items,
  isStreaming,
  attachments,
  phase = "settled",
  settledContent,
  annotateMessageId,
}: {
  items: ChatTimelineItem[];
  isStreaming?: boolean;
  attachments?: import("@multica/core/types").Attachment[];
  phase?: "streaming" | "settled";
  settledContent?: string;
  /** Persisted message whose settled answer readers can annotate. */
  annotateMessageId?: string;
}) {
  if (phase === "settled" && settledContent !== undefined) {
    const { preface, middle } = splitTimeline(items);
    const processItems = [...preface, ...middle];
    return (
      <>
        {processItems.length > 0 && (
          <OuterProcessFold
            key="process"
            items={processItems}
            isStreaming={false}
            attachments={attachments}
            phase="settled"
            stepCount={middle.length}
          />
        )}
        <AnnotatableAnswer key="answer" messageId={annotateMessageId}>
          <RichContent
            content={settledContent}
            attachments={attachments}
            density="compact"
            phase="settled"
            className="leading-relaxed"
          />
        </AnnotatableAnswer>
      </>
    );
  }

  const { preface, middle, final } = splitTimeline(items);
  // While a tool is still running there is no trailing answer yet, so the
  // agent's latest narration is lifted out of the fold and rendered below it
  // as prose — that is the line the user needs to act on. Earlier narration
  // stays inside the single fold as history, and once trailing text starts
  // streaming it is already `final` and shows as the answer. Whitespace-only
  // trailing text (or text a hidden protocol was stripped from) is not an
  // answer yet, so it neither ends the lift nor renders an empty answer block.
  const hasFinalText = final.some((t) => (t.content ?? "").trim().length > 0);
  const { fold, narration } =
    isStreaming && !hasFinalText
      ? liftLatestNarration(middle)
      : { fold: middle, narration: [] as ChatTimelineItem[] };

  return (
    <>
      {preface.length > 0 && (
        <RichContent
          key="preface"
          content={preface.map((t) => t.content ?? "").join("")}
          attachments={attachments}
          density="compact"
          phase={phase}
          className="leading-relaxed"
        />
      )}
      {fold.length > 0 && (
        <OuterProcessFold
          key="process"
          items={fold}
          isStreaming={!!isStreaming}
          attachments={attachments}
          phase={phase}
        />
      )}
      {narration.length > 0 && (
        <RichContent
          key={`narration:${narration[0]!.seq}`}
          content={narration.map((t) => t.content ?? "").join("")}
          attachments={attachments}
          density="compact"
          phase={phase}
          className="leading-relaxed"
        />
      )}
      {hasFinalText && (
        // Same element type as the settled answer so the handoff keeps it mounted.
        <AnnotatableAnswer key="answer">
          <RichContent
            content={final.map((t) => t.content ?? "").join("")}
            attachments={attachments}
            density="compact"
            phase={phase}
            className="leading-relaxed"
          />
        </AnnotatableAnswer>
      )}
    </>
  );
}

type ProcessBadgeKind = "thinking" | "terminal" | "search" | "file" | "tool";

function classifyProcessKind(item: ChatTimelineItem): ProcessBadgeKind | null {
  if (item.type === "thinking") return "thinking";
  if (item.type !== "tool_use") return null;
  const name = (item.tool ?? "").toLowerCase();
  if (/bash|shell|exec|terminal|cmd|run_command/.test(name)) return "terminal";
  if (/search|grep|find|glob|web|fetch|browse/.test(name)) return "search";
  if (/read|write|edit|file|patch|view|list_dir/.test(name)) return "file";
  return "tool";
}

const PROCESS_BADGE_ICONS: Record<ProcessBadgeKind, typeof Brain> = {
  thinking: Brain,
  terminal: Terminal,
  search: Search,
  file: FileText,
  tool: Wrench,
};

function renderAnimatedStepLabel(text: string, count: number) {
  const token = String(count);
  const idx = text.indexOf(token);
  if (idx === -1) return text;
  return (
    <span className="inline-flex items-baseline whitespace-pre">
      {text.slice(0, idx)}
      <NumberFlow value={count} format={{ maximumFractionDigits: 0 }} />
      {text.slice(idx + token.length)}
    </span>
  );
}

function OuterProcessFold({
  items,
  isStreaming,
  attachments,
  phase = "settled",
  stepCount,
}: {
  items: ChatTimelineItem[];
  isStreaming?: boolean;
  attachments?: import("@multica/core/types").Attachment[];
  phase?: "streaming" | "settled";
  stepCount?: number;
}) {
  const { t } = useT("chat");
  const { t: tAgents } = useT("agents");
  // Collapsed by default — while streaming the header already carries the
  // latest step summary. The user can still open the fold to watch the steps,
  // and the effect below closes it again once the task settles. The settle
  // collapse used to fall out of a remount: the live TimelineView was torn
  // down and the persisted one mounted closed. The row is now stable across
  // that handoff (MUL-4922) — which is the point, it keeps Mermaid and HTML
  // blocks alive — so the collapse has to be expressed directly.
  const [open, setOpen] = useState(false);
  const wasStreaming = useRef(!!isStreaming);
  useEffect(() => {
    if (wasStreaming.current && !isStreaming) setOpen(false);
    wasStreaming.current = !!isStreaming;
  }, [isStreaming]);
  const displayedStepCount = stepCount ?? items.length;
  const badgeKinds = useMemo(() => {
    const seen: ProcessBadgeKind[] = [];
    for (const item of items) {
      const kind = classifyProcessKind(item);
      if (kind && !seen.includes(kind)) {
        seen.push(kind);
        if (seen.length === 3) break;
      }
    }
    return seen;
  }, [items]);
  const stepLabel = t(($) => $.message_list.process_steps, { count: displayedStepCount });

  // Streaming header: the latest step's one-line summary. Tool results are
  // skipped (an unnamed empty one would otherwise blank the label or flush
  // the tool's arg summary) and so is text (history or blank narration must
  // not replace the tool summary either).
  let latestItem: ChatTimelineItem | undefined;
  if (isStreaming) {
    for (let index = items.length - 1; index >= 0; index--) {
      const item = items[index]!;
      if (item.type !== "tool_result" && item.type !== "text") {
        latestItem = item;
        break;
      }
    }
  }
  const latestLabel = latestItem?.type === "tool_use" ? latestItem.tool ?? "" : "";
  const latestSummary = latestItem
    ? traceEventSummary(latestItem, {
        morePaths: (path, extraCount) =>
          tAgents(($) => $.transcript.patch_summary_more, { path, extra: extraCount }),
      })
    : "";
  const tooltip = [latestLabel, latestSummary].filter(Boolean).join(" · ");

  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <TruncatedTooltip content={tooltip}>
        <CollapsibleTrigger className="flex max-w-full min-w-0 items-center gap-1.5 text-caption text-muted-foreground hover:text-foreground transition-colors">
          <ChevronRight
            className={cn(
              "size-3 shrink-0 transition-[rotate] duration-150 ease-ui-out motion-reduce:transition-none",
              open && "rotate-90",
            )}
          />
          {badgeKinds.length > 0 && (
            <span
              aria-hidden="true"
              data-slot="process-badges"
              className="inline-flex shrink-0 items-center -space-x-1"
            >
              {badgeKinds.map((kind) => {
                const Icon = PROCESS_BADGE_ICONS[kind];
                return (
                  <span
                    key={kind}
                    className="inline-flex size-4 items-center justify-center rounded-full bg-surface text-muted-foreground ring-1 ring-surface-border animate-in fade-in-0 zoom-in-75 duration-150 ease-ui-out motion-reduce:animate-none"
                  >
                    <Icon className="size-2.5" />
                  </span>
                );
              })}
            </span>
          )}
          <span className="sr-only">{stepLabel}</span>
          <span aria-hidden="true" className="shrink-0">
            {renderAnimatedStepLabel(stepLabel, displayedStepCount)}
          </span>
          {(latestLabel || latestSummary) && (
            <span aria-hidden="true" className="shrink-0">
              ·
            </span>
          )}
          {latestLabel && (
            <span className="max-w-[60%] shrink-0 truncate">{latestLabel}</span>
          )}
          {latestSummary && (
            <span className="min-w-0 truncate">{latestSummary}</span>
          )}
        </CollapsibleTrigger>
      </TruncatedTooltip>
      <CollapsibleContent>
        <div className="mt-1 rounded-lg border bg-muted/20 p-2 space-y-0.5">
          {items.map((item) => (
            <div
              key={item.seq}
              className={cn(
                isStreaming && "animate-in fade-in-0 duration-150 ease-ui-out motion-reduce:animate-none",
              )}
            >
              {item.type === "text" ? (
                <MiddleTextRow
                  item={item}
                  attachments={attachments}
                  phase={phase}
                />
              ) : (
                <ItemRow item={item} />
              )}
            </div>
          ))}
        </div>
      </CollapsibleContent>
    </Collapsible>
  );
}

// Intermediate text segment rendered inside the outer fold. Visually
// down-shifted (xs / muted) so it reads as part of the agent's process,
// not the final answer — the final answer renders below the fold at full
// prose size.
function MiddleTextRow({
  item,
  attachments,
  phase = "settled",
}: {
  item: ChatTimelineItem;
  attachments?: import("@multica/core/types").Attachment[];
  phase?: "streaming" | "settled";
}) {
  return (
    <div className="py-0.5 text-caption text-muted-foreground">
      <RichContent
        content={item.content ?? ""}
        attachments={attachments}
        density="compact"
        phase={phase}
      />
    </div>
  );
}

// ─── Individual item rows ────────────────────────────────────────────────

function ItemRow({ item }: { item: ChatTimelineItem }) {
  switch (item.type) {
    case "tool_use":
      return <ToolCallRow item={item} />;
    case "tool_result":
      return <ToolResultRow item={item} />;
    case "thinking":
      return <ThinkingRow item={item} />;
    case "error":
      return <ErrorRow item={item} />;
    default:
      return null;
  }
}

function ToolCallRow({ item }: { item: ChatTimelineItem }) {
  const { t } = useT("agents");
  const [open, setOpen] = useState(false);
  // Tool input is arbitrary JSON: an MCP tool can pass `query` or `path` as an
  // object (#8835), so the summary must come from the type-checked presenter.
  const summary = traceToolArgSummary(item.input, {
    morePaths: (path, extraCount) =>
      t(($) => $.transcript.patch_summary_more, { path, extra: extraCount }),
  });
  const hasInput = item.input && Object.keys(item.input).length > 0;
  const command = useMemo(() => readCommandInput(item.input), [item.input]);
  const tooltip = [item.tool, summary].filter(Boolean).join(" · ");

  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <TruncatedTooltip content={tooltip}>
        <CollapsibleTrigger className="flex w-full items-center gap-1.5 rounded-xs px-1 -mx-1 py-0.5 text-caption hover:bg-accent/30 transition-colors">
          <ChevronRight
            className={cn(
              "h-3 w-3 shrink-0 text-muted-foreground transition-transform duration-150 ease-ui-out motion-reduce:transition-none",
              open && "rotate-90",
              !hasInput && "invisible",
            )}
          />
          <span className="max-w-[60%] shrink-0 truncate font-medium text-foreground">{item.tool}</span>
          {summary && <span className="truncate text-muted-foreground">{summary}</span>}
        </CollapsibleTrigger>
      </TruncatedTooltip>
      {hasInput && (
        <CollapsibleContent>
          {command ? (
            // Same capped box as every other input and result in the panel, so a
            // long script scrolls in place instead of stretching the chat. The
            // command reads in the foreground colour, its arguments stay muted.
            <pre className="ml-[18px] mt-0.5 max-h-32 overflow-auto rounded-xs bg-muted/50 p-2 text-caption text-muted-foreground whitespace-pre-wrap wrap-anywhere">
              <div className="text-foreground">{command.command}</div>
              {command.params && <div className="mt-1.5">{command.params}</div>}
            </pre>
          ) : (
            <pre className="ml-[18px] mt-0.5 max-h-32 overflow-auto rounded-xs bg-muted/50 p-2 text-caption text-muted-foreground whitespace-pre-wrap break-all">
              {JSON.stringify(item.input, null, 2)}
            </pre>
          )}
        </CollapsibleContent>
      )}
    </Collapsible>
  );
}

function ToolResultRow({ item }: { item: ChatTimelineItem }) {
  const { t } = useT("chat");
  const [open, setOpen] = useState(false);
  const output = item.output ?? "";
  if (!output) return null;

  const preview = output.length > 120 ? output.slice(0, 120) + "..." : output;
  const labelPrefix = item.tool
    ? t(($) => $.message_list.tool_result_named, { tool: item.tool })
    : t(($) => $.message_list.tool_result_unnamed);

  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <CollapsibleTrigger className="flex w-full items-start gap-1.5 rounded-xs px-1 -mx-1 py-0.5 text-caption hover:bg-accent/30 transition-colors">
        <ChevronRight
          className={cn(
            "h-3 w-3 shrink-0 text-muted-foreground transition-transform duration-150 ease-ui-out motion-reduce:transition-none mt-0.5",
            open && "rotate-90",
          )}
        />
        <span className="text-muted-foreground truncate">
          {labelPrefix}{preview}
        </span>
      </CollapsibleTrigger>
      <CollapsibleContent>
        <pre className="ml-[18px] mt-0.5 max-h-40 overflow-auto rounded-xs bg-muted/50 p-2 text-caption text-muted-foreground whitespace-pre-wrap break-all">
          {output.length > 4000 ? output.slice(0, 4000) + "\n... (truncated)" : output}
        </pre>
      </CollapsibleContent>
    </Collapsible>
  );
}

function ThinkingRow({ item }: { item: ChatTimelineItem }) {
  const [open, setOpen] = useState(false);
  const text = item.content ?? "";
  if (!text) return null;

  const preview = text.length > 150 ? text.slice(0, 150) + "..." : text;

  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <CollapsibleTrigger className="flex w-full items-start gap-1.5 rounded-xs px-1 -mx-1 py-0.5 text-caption hover:bg-accent/30 transition-colors">
        <Brain className="h-3 w-3 shrink-0 text-faint-foreground mt-0.5" />
        <span className="text-muted-foreground italic truncate">{preview}</span>
      </CollapsibleTrigger>
      <CollapsibleContent>
        <pre className="ml-[18px] mt-0.5 max-h-40 overflow-auto rounded-xs bg-muted/30 p-2 text-caption text-muted-foreground whitespace-pre-wrap break-words">
          {text}
        </pre>
      </CollapsibleContent>
    </Collapsible>
  );
}

function ErrorRow({ item }: { item: ChatTimelineItem }) {
  return (
    <div className="flex items-start gap-1.5 px-1 -mx-1 py-0.5 text-caption">
      <AlertCircle className="h-3 w-3 shrink-0 text-destructive mt-0.5" />
      <span className="text-destructive">{item.content}</span>
    </div>
  );
}

// ─── Shared ──────────────────────────────────────────────────────────────
