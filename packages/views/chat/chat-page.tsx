"use client";

import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { ArrowLeft, Bot, MessageSquare, Plus, Search } from "@multica/ui/icons";
import { toast } from "sonner";
import { Button } from "@multica/ui/components/ui/button";
import { IconButton } from "@multica/ui/components/common/icon-button";
import { useIsCompact } from "@multica/ui/hooks/use-mobile";
import { cn } from "@multica/ui/lib/utils";
import { useReducedMotion } from "@multica/core/appearance";
import { useCurrentWorkspace, useRequiredWorkspaceSlug, useWorkspacePaths } from "@multica/core/paths";
import { autoCompactThresholdTokens, resolveAutoCompact } from "@multica/core/workspace/auto-compact";
import {
  getCurrentSlug,
  getWorkspaceRehydrationGeneration,
  subscribeToWorkspaceRehydration,
} from "@multica/core/platform";
import { useChatStore } from "@multica/core/chat";
import { chatKeys, chatQuickActionsPendingOptions } from "@multica/core/chat/queries";
import { useRegenerateChatQuickActions } from "@multica/core/chat/mutations";
import { useQuickActionsPendingTimeout } from "@multica/core/chat/use-quick-actions-pending-timeout";
import { useQuickActionsFailureToast } from "./components/use-quick-actions-failure-toast";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { runtimeListOptions } from "@multica/core/runtimes/queries";
import type { Agent, ChatSession } from "@multica/core/types";
import { CollectionPageState } from "../layout/collection-page";
import { CollapsedNavTrigger, PageHeader } from "../layout/page-header";
import { PanelHeader } from "../layout/panel-nav";
import { useListColumnCollapsed } from "../layout/app-shell-context";
import { ListColumn } from "../layout/list-column";
import { useBackOrReplace, useNavigation } from "../navigation";
import { useT } from "../i18n";
import {
  ChatMessageList,
  ChatMessageSkeleton,
  type ChatMessageEnterTransition,
} from "./components/chat-message-list";
import { ChatInput } from "./components/chat-input";
import { ChatQueue } from "./components/chat-queue";
import { ChatWakeupStrip, useChatWakeups } from "./components/chat-wakeups";
import { ChatThreadList } from "./components/chat-thread-list";
import { ChatSessionHeader } from "./components/chat-session-header";
import { useChatRename } from "./components/use-chat-rename";
import { useChatFork } from "./components/use-chat-fork";
import { useDmSessionSurface } from "./components/use-dm-session-surface";
import { canForkSession } from "./lib/can-fork-session";
import { EmptyState } from "./components/chat-empty-state";
import { NewChatButton } from "./components/new-chat-button";
import { useChatController } from "./components/use-chat-controller";
import { useEntryLastReadAt } from "./components/use-entry-last-read-at";
import { useChatSessionPrefetch } from "./components/use-chat-session-prefetch";
import { OfflineBanner } from "./components/offline-banner";
import { NoAgentBanner } from "./components/no-agent-banner";
import { ArchivedAgentBanner } from "./components/archived-agent-banner";
import { AgentAccessRevokedBanner } from "./components/agent-access-revoked-banner";
import { RuntimeRequiredBanner } from "./components/runtime-required-banner";
import { InteractiveLoginBanner } from "./components/interactive-login-banner";
import { ChatAnnotationContext } from "./components/chat-annotation-context";
import { useChatAnnotations } from "./components/use-chat-annotations";
import { useQuoteRequest } from "./components/use-quote-request";
import { ChatAppRequests } from "../common/app-requests";
import { useRegisterCommandBarContext } from "../search/register-context";
import { useSearchStore } from "@multica/core/command-bar";
import { CollapsibleSlot } from "./components/collapsible-slot";
import { IssuePeekHost } from "../issues/components/issue-peek";
import { ChatPeekScope } from "./components/chat-peek-scope";
import { useVisualViewportKeyboard } from "./components/use-visual-viewport-keyboard";

/**
 * Chat tab — the first-class two-pane surface (thread list on the left,
 * conversation on the right), mirroring the Inbox page layout. Shares all
 * conversation logic with the floating FAB via `useChatController`; the
 * left rail reuses `ChatThreadList`.
 *
 * Selection is URL-addressable via `?session=<id>` so a thread can be
 * deep-linked, opened from a notification, and survive refresh. The chat
 * store's `activeSessionId` stays the source of truth (both surfaces read
 * it); the URL is kept in sync in both directions. One store → URL effect is
 * the only writer: user selection and "new chat" record a `push` intent in the
 * store first so Back walks list > A > B, and every other change (a new chat
 * receiving its server ID, archive, delete, realtime) replaces the entry.
 * An unsent new chat is `?new=1`. `?agent=<id>` is the
 * complementary one-shot deep link for a NEW chat: it starts a fresh compose
 * bound to that agent and is then stripped from the URL.
 *
 * Starting a chat is where the agent is chosen: the header ⊕ opens an agent
 * picker (see NewChatButton), so the compose box no longer needs its own
 * agent selector. Unlike the FAB, this page passes no `contextItems` to
 * `ChatInput`, so its `@` mentions fall back to manual search (issue-comment
 * style).
 */
export function ChatPage() {
  // The DM list chip lives for as long as Chat is open; leaving Chat resets it.
  useEffect(() => () => useChatStore.getState().resetListView(), []);
  const { t } = useT("chat");
  const { t: tSearch } = useT("search");
  const { t: tIssues } = useT("issues");
  const { pathname, searchParams, push, replace } = useNavigation();
  const backOrReplace = useBackOrReplace();
  const workspaceSlug = useRequiredWorkspaceSlug();
  const wsPaths = useWorkspacePaths();
  const workspace = useCurrentWorkspace();
  const qc = useQueryClient();
  // App Router can retain this page after navigation. Once the URL belongs
  // to another route, this instance must stop reconciling shared chat state.
  // Also check the live workspace mirror in each effect: the incoming layout
  // can rehydrate the store before this page observes the destination URL.
  const isCurrentChatRoute = pathname === wsPaths.chat();
  const isCompact = useIsCompact();
  const compactConversationRef = useRef<HTMLDivElement>(null);
  const keyboard = useVisualViewportKeyboard(compactConversationRef);

  const isSurfaceActive = isCurrentChatRoute && getCurrentSlug() === workspaceSlug;
  const c = useChatController({
    isActive: isSurfaceActive,
  });
  // Captured while this surface is the live one, so a retained inactive page
  // never freezes a stale cursor; it captures afresh when the page returns.
  const entryLastRead = useEntryLastReadAt(
    isSurfaceActive ? c.activeSessionId : null,
    c.currentSession,
  );
  const prefetchSession = useChatSessionPrefetch({
    wsId: c.wsId,
    sessions: c.sessions,
    activeSessionId: c.activeSessionId,
    isActive: isSurfaceActive,
  });
  const reduceMotion = useReducedMotion();
  const { data: quickActionsPending = null } = useQuery(
    chatQuickActionsPendingOptions(c.activeSessionId ?? ""),
  );
  // Drop a stuck pending marker (dead daemon / failed supplement) so the pill
  // spinner stops and a later refresh starts clean (MUL-5149).
  useQuickActionsPendingTimeout(c.activeSessionId ?? null, quickActionsPending);
  // Toast when an accepted refresh later fails in the daemon (async half).
  useQuickActionsFailureToast(c.activeSessionId ?? null);
  const wakeups = useChatWakeups(c.activeSessionId);
  const regenerateQuickActions = useRegenerateChatQuickActions();
  const urlSession = searchParams.get("session") || null;
  const urlAgent = searchParams.get("agent") || null;
  // `?new=1` is an unsent new chat, so Back from it and a refresh behave.
  const urlNew = searchParams.get("new") === "1";
  // `?message=` is a one-shot jump from a decision card; it only applies once
  // the list shows the session named beside it.
  const urlMessage = searchParams.get("message") || null;
  // A cached transcript can predate the target (a card opened right after it
  // was proposed). The first miss refetches once and re-arms the jump; only a
  // miss on fresh data is reported.
  const jumpKey = urlSession && urlMessage ? `${urlSession}:${urlMessage}` : null;
  const [retriedJump, setRetriedJump] = useState<string | null>(null);
  const [refetchingJump, setRefetchingJump] = useState(false);
  const settleJump = (outcome: "landed" | "missing") => {
    if (outcome === "missing" && urlSession && jumpKey && retriedJump !== jumpKey) {
      setRetriedJump(jumpKey);
      setRefetchingJump(true);
      void qc
        .refetchQueries({ queryKey: chatKeys.messagesPage(urlSession), exact: true })
        .catch(() => {})
        .finally(() => setRefetchingJump(false));
      return;
    }
    if (outcome === "missing") toast.error(t(($) => $.decision.message_unavailable));
    replace(urlSession ? `${wsPaths.chat()}?session=${urlSession}` : wsPaths.chat());
  };

  const showsMessageList =
    c.hasMessages ||
    !!c.currentSession?.continued_from_session_id ||
    !!c.currentSession?.continued_into_session_id ||
    !!c.currentSession?.forked_from_session_id;
  // The list reports a missing target; an empty chat never mounts it, so the
  // jump settles here once the chat has loaded and has nothing to scroll to.
  const emptyChatLoaded =
    !!c.currentSession && c.messagesLoaded && !c.showSkeleton && !showsMessageList;
  const jumpTargetsEmptyChat = !!urlMessage && urlSession === c.activeSessionId && emptyChatLoaded;
  const settledEmptyJump = useRef<string | null>(null);
  useEffect(() => {
    // Forget the target once the URL drops it, so the same hit can settle again.
    if (!urlMessage) {
      settledEmptyJump.current = null;
      if (retriedJump) setRetriedJump(null);
    }
    if (!jumpTargetsEmptyChat || refetchingJump) return;
    // The refetched chat settles once more: first pass retries, second reports.
    const settleKey = `${urlMessage}:${retriedJump === jumpKey ? "retried" : "first"}`;
    if (settledEmptyJump.current === settleKey) return;
    settledEmptyJump.current = settleKey;
    settleJump("missing");
    // eslint-disable-next-line react-hooks/exhaustive-deps -- settle once per target and pass
  }, [jumpTargetsEmptyChat, urlMessage, refetchingJump, retriedJump]);

  // A user navigation asks for a history entry; anything else replaces the
  // current one. The intent is one-shot: the store → URL effect consumes it.
  // A change to the URL the user is already on records nothing, so the intent
  // cannot outlive the effect that would consume it.
  const requestNav = (mode: "push" | "replace", newChat: boolean) =>
    useChatStore.getState().requestNav({ mode, newChat });
  const navIntent = useChatStore((s) => s.navIntent);
  // The write this page made and the router has not published yet. The store
  // updates in the same tick, so the effect runs again (the consumed intent
  // is itself a store change) before the URL shows the target. That run must
  // not read the stale URL as a request to change it back.
  const pendingWrite = useRef<{ liveSession: string | null } | null>(null);

  // "Composing a brand-new chat" — the user hit ⊕ but hasn't sent yet, so no
  // session exists. The URL owns it (`?new=1`), so Back, Forward and refresh
  // agree with the pane. At compact widths it decides list-vs-conversation;
  // on desktop the conversation pane is always mounted.
  const composingNew = urlNew;
  const { handleRename, renameRequest } = useChatRename(c.currentSession);

  // Two-way sync between the URL (`?session=`) and the chat store's
  // activeSessionId. Both effects read the LIVE store value via
  // `useChatStore.getState()` rather than the render-captured `c.activeSessionId`.
  // That is what keeps them from fighting on mount: a naive mirror effect fires
  // with the stale (null) snapshot and "corrects" the URL by stripping the
  // session before the URL→store effect has applied — breaking deep links and
  // making selection / new-chat feel unresponsive. Reading getState() sees the
  // value the sibling effect just wrote, so the reconciliation converges in one
  // pass and is idempotent under StrictMode's double-invoke.

  // URL → store: deep link, refresh, notification click, back/forward.
  // A bare `/chat` entered from another route (rail, shortcut) keeps the
  // active session: the store → URL effect writes it back into the URL.
  const enteredBare = useRef(!urlSession && !urlNew && !urlAgent);
  useEffect(() => {
    if (!isCurrentChatRoute || getCurrentSlug() !== workspaceSlug) return;
    pendingWrite.current = null;
    // Cleared by the first URL change, not by this run: StrictMode runs it twice.
    if (urlSession || urlNew) enteredBare.current = false;
    else if (enteredBare.current) return;
    if (urlSession !== useChatStore.getState().activeSessionId) {
      c.setActiveSession(urlSession);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- reconcile URL/route changes, not store updates
  }, [isCurrentChatRoute, workspaceSlug, urlSession, urlNew]);

  // The workspace layout publishes the workspace in an effect, and the chat
  // store rehydrates from that workspace one microtask later. A page that
  // mounts in the same commit syncs the URL before either has happened (or is
  // skipped by the guard above), and the rehydration then replaces the
  // selection the URL names; the store → URL effect would write that back and
  // strip a deep link. The URL stays authoritative when it names a thread, so
  // re-apply it after every rehydration. A URL without a thread leaves the
  // workspace's persisted selection to the store → URL effect as before.
  const rehydrations = useSyncExternalStore(
    subscribeToWorkspaceRehydration,
    getWorkspaceRehydrationGeneration,
    () => 0,
  );
  useEffect(() => {
    if (!isCurrentChatRoute || getCurrentSlug() !== workspaceSlug) return;
    if (urlSession && urlSession !== useChatStore.getState().activeSessionId) {
      c.setActiveSession(urlSession);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- re-apply the URL after a rehydration, not on every URL change
  }, [rehydrations]);

  // store → URL: the single URL writer. A user selection or new chat arrives
  // with a `push` intent; a session created by sending, archive advancing the
  // selection, a delete and realtime changes carry none and replace.
  useEffect(() => {
    const intent = useChatStore.getState().consumeNavIntent();
    if (!isCurrentChatRoute || getCurrentSlug() !== workspaceSlug) return;
    const base = wsPaths.chat();
    const live = useChatStore.getState().activeSessionId;
    const keepNewChat = intent ? intent.newChat : urlNew;
    const target = live ? `${base}?session=${live}` : keepNewChat ? `${base}?new=1` : base;
    const current = urlSession
      ? `${base}?session=${urlSession}`
      : urlNew
        ? `${base}?new=1`
        : base;
    if (target === current) {
      pendingWrite.current = null;
      return;
    }
    if (!intent && pendingWrite.current?.liveSession === live) return;
    pendingWrite.current = { liveSession: live };
    if (intent?.mode === "push") push(target);
    else replace(target);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- reconcile store/route changes, not URL updates
  }, [isCurrentChatRoute, workspaceSlug, c.activeSessionId, navIntent]);

  const listCollapsed = useListColumnCollapsed();

  // `?agent=` intent bookkeeping. The ref holds the param value already
  // consumed (or superseded) so the effect below fires at most once per deep
  // link — it also bridges the async window between replace() and the
  // searchParams actually dropping the param. Any explicit user action must
  // supersede a still-pending intent: agent/member queries can resolve late,
  // and a deferred intent firing after the user picked a thread (or started
  // another chat) would clobber that choice.
  const consumedAgentIntent = useRef<string | null>(null);
  const supersedeAgentIntent = () => {
    if (urlAgent) consumedAgentIntent.current = urlAgent;
  };

  // Directional hint for in-page session transitions: archiving the current
  // thread plays a subtle directional glide aligned with list order ("next" or
  // "prev"); direct clicks or URL switches use a gentle opacity fade. Initial
  // page load has no transition so first paint lands immediately.
  const [sessionTransition, setSessionTransition] = useState<{
    sessionId: string | null;
    direction: ChatMessageEnterTransition;
  } | null>(null);
  const [prevActiveSessionId, setPrevActiveSessionId] = useState<string | null>(
    c.activeSessionId,
  );
  if (c.activeSessionId !== prevActiveSessionId) {
    setPrevActiveSessionId(c.activeSessionId);
    if (
      prevActiveSessionId !== null &&
      c.activeSessionId !== null &&
      sessionTransition?.sessionId !== c.activeSessionId
    ) {
      setSessionTransition({ sessionId: c.activeSessionId, direction: "fade" });
    }
  }
  const activeTransition: ChatMessageEnterTransition | null =
    sessionTransition?.sessionId === c.activeSessionId
      ? sessionTransition.direction
      : null;

  const handleSelect = (session: ChatSession) => {
    supersedeAgentIntent();
    if (session.id !== c.activeSessionId) {
      setSessionTransition({ sessionId: session.id, direction: "fade" });
    }
    if (session.id !== urlSession) requestNav("push", false);
    c.handleSelectSession(session);
  };
  const { handleFork } = useChatFork(c.currentSession, handleSelect);

  // Single archive path for both entry points (thread-list row + conversation
  // header). The server accepts the archive first; a failure keeps the session
  // open. Then, when the archived chat is the one in view, move the pane off
  // it: on desktop advance to the next chat (Inbox-style); when compact go back
  // through history. Archiving any other chat leaves the view put.
  const dm = useDmSessionSurface({
    session: c.currentSession,
    sessions: c.sessions,
    send: c.handleSend,
    onOpenSession: handleSelect,
    onArchived: (session) => {
      if (session.id !== useChatStore.getState().activeSessionId) return;
      if (isCompact) {
        setSessionTransition(null);
        backOrReplace(wsPaths.chat());
      } else {
        const result = c.advanceSelectionAfterArchive(session);
        if (result?.moved) {
          setSessionTransition({
            sessionId: result.targetSessionId,
            direction: result.direction ?? "fade",
          });
        }
      }
    },
    onUnseen: (session) => {
      if (session.id !== useChatStore.getState().activeSessionId) return;
      if (isCompact) backOrReplace(wsPaths.chat());
      else c.setActiveSession(null);
    },
    onRename: handleRename,
    onFork: canForkSession(c.currentSession) ? handleFork : undefined,
  });
  const handleArchive = (session: ChatSession) => {
    supersedeAgentIntent();
    return dm.archive(session);
  };

  const startNewChat = (agent: Agent | null, { fromIntent = false } = {}) => {
    // A manual ⊕ pick outranks a pending deep link; when called FROM the
    // intent effect the ref is already set to this param, so this is a no-op.
    supersedeAgentIntent();
    setSessionTransition(null);
    // The deep link already owns the current entry: it becomes `?new=1`.
    if (fromIntent) requestNav("replace", true);
    else if (urlSession || !urlNew) requestNav("push", true);
    if (agent) c.handleStartNewChat(agent);
    else c.handleNewChat();
  };

  const changeProjectContext = (projectId: string | null) => {
    if (projectId === c.activeProjectId) return;
    c.handleProjectChange(projectId);
    // Removing a project stays in the current conversation. Choosing a
    // project for an existing conversation starts a clean session, and a
    // compact layout must stay in the compose pane after activeSessionId is
    // cleared.
    if ((!c.currentSession || projectId !== null) && (urlSession || !urlNew)) {
      requestNav(c.currentSession ? "push" : "replace", true);
    }
  };

  // The command bar calls the page's own handlers so archiving or re-scoping
  // from it moves the pane exactly like the header controls do.
  const commandBarHandlersRef = useRef({ handleArchive, changeProjectContext });
  useEffect(() => {
    commandBarHandlersRef.current = { handleArchive, changeProjectContext };
  });
  const commandBarSession = c.currentSession ?? null;
  useRegisterCommandBarContext(
    useMemo(
      () =>
        commandBarSession
          ? {
              kind: "chat",
              session: commandBarSession,
              archive: (session: ChatSession) => commandBarHandlersRef.current.handleArchive(session),
              changeProject: (projectId: string | null) =>
                commandBarHandlersRef.current.changeProjectContext(projectId),
            }
          : null,
      [commandBarSession],
    ),
  );

  // URL → new chat: `?agent=<id>` is the deep link used by "DM" entry points
  // (e.g. the agent detail page) to land on a fresh compose bound to that
  // agent. The permission-filtered agent list loads async, so the intent is
  // consumed on the render where the agent resolves, then the param is
  // stripped so refresh / the session sync above don't replay it. The ref
  // resets once the param is gone so a later identical deep link fires again.
  // A settled miss (access revoked, agent archived, bad id) is a denial: it
  // explains itself with a toast and consumes the intent so a later refetch
  // that surfaces the agent cannot start a chat without a fresh click. While
  // the queries are still loading the intent simply stays pending.
  useEffect(() => {
    if (!isCurrentChatRoute || getCurrentSlug() !== workspaceSlug) return;
    if (!urlAgent) {
      consumedAgentIntent.current = null;
      return;
    }
    if (consumedAgentIntent.current === urlAgent) return;
    const agent = c.availableAgents.find((a) => a.id === urlAgent);
    if (agent) {
      consumedAgentIntent.current = urlAgent;
      startNewChat(agent, { fromIntent: true });
      return;
    }
    if (c.agentsSettled) {
      consumedAgentIntent.current = urlAgent;
      toast.error(t(($) => $.page.agent_link_no_access));
      replace(wsPaths.chat());
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- consume when the URL param or the resolving agent list changes
  }, [isCurrentChatRoute, workspaceSlug, urlAgent, c.availableAgents, c.agentsSettled]);

  const newChatButton = (
    <NewChatButton
      agents={c.availableAgents}
      userId={c.user?.id}
      sessions={c.sessions}
      onStart={startNewChat}
      side="bottom"
    />
  );

  const listHeader = (
    <PanelHeader as="h1" title={t(($) => $.page.title)} leading={<CollapsedNavTrigger />}>
      {isCompact && (
        <IconButton
          label={tSearch(($) => $.trigger.label)}
          tooltipSide="bottom"
          className="text-muted-foreground"
          onClick={() => useSearchStore.getState().setOpen(true)}
        >
          <Search />
        </IconButton>
      )}
      {newChatButton}
    </PanelHeader>
  );

  const listBody = (
    <div className="px-2 py-1">
      <ChatThreadList
        sessions={c.sessions}
        agents={c.agents}
        activeSessionId={c.activeSessionId}
        onSelectSession={handleSelect}
        onArchive={handleArchive}
        loadState={c.sessionsLoaded ? undefined : c.sessionsFailed ? "error" : "loading"}
        onRetry={() => void c.refetchSessions()}
        onPrefetchSession={prefetchSession}
      />
    </div>
  );

  const compactConversation = isCompact && (!!c.activeSessionId || composingNew);
  // Nothing to talk to and nothing to reread: the composer would only be a
  // disabled box, so the page explains the prerequisite instead.
  const noAgentPage = c.noAgent && c.sessions.length === 0;
  const noAgentState = (
    <CollectionPageState
      icon={Bot}
      title={t(($) => $.page.no_agent_title)}
      description={t(($) => $.page.no_agent_description)}
      actions={
        <Button size="sm" onClick={() => push(wsPaths.newAgent())}>
          <Plus aria-hidden="true" />
          {t(($) => $.page.no_agent_action)}
        </Button>
      }
    />
  );
  // Back follows real history; the list is only the fallback.
  const backToList = () => {
    setSessionTransition(null);
    if (c.activeSessionId || urlNew) backOrReplace(wsPaths.chat());
  };

  // The conversation pane: message list / skeleton / empty above a persistent
  // banner + input. Identical composition to the floating window's body, so a
  // brand-new chat (no active session) shows the agent-aware empty state + input.
  // No compose-box agent selector — the agent is fixed when the chat starts.
  // `@container`: the conversation column's gutter (CHAT_GUTTER) widens with
  // THIS pane, which the user resizes independently of the browser window.
  const queuedTasks = c.pendingTask?.queued_tasks ?? [];
  const [trailingWakeupIds, setTrailingWakeupIds] = useState<string[]>([]);
  const autoCompact = resolveAutoCompact(workspace?.settings, c.activeAgent?.runtime_config);
  // CHE-12790: an Antigravity DM compacts inside agy at its own limit, never at
  // the server threshold, so no server threshold is shown for it.
  const { data: runtimes = [] } = useQuery({ ...runtimeListOptions(c.wsId), enabled: !!c.wsId });
  const compactsInRuntime =
    runtimes.find((r) => r.id === c.activeAgent?.runtime_id)?.provider === "antigravity";
  const autoCompactTokens = compactsInRuntime
    ? null
    : autoCompactThresholdTokens(autoCompact, c.currentSession?.context_window);
  const { quoteRequest, quote, handleQuoteApplied } = useQuoteRequest();
  const annotation = useChatAnnotations({
    sessionId: c.activeSessionId,
    messages: c.messages,
    agentName: c.activeAgent?.name,
    enabled:
      !c.isSessionArchived &&
      !c.isAgentArchived &&
      !c.isAgentAccessRevoked &&
      c.isAgentRuntimeBound &&
      !c.noAgent,
  });
  const statusBanner = c.isAgentAccessRevoked ? (
    <AgentAccessRevokedBanner agentName={c.activeAgent?.name} />
  ) : c.noAgent ? (
    <NoAgentBanner />
  ) : c.isAgentArchived ? (
    <ArchivedAgentBanner agentName={c.activeAgent?.name} />
  ) : !c.isAgentRuntimeBound && c.activeAgent ? (
    <RuntimeRequiredBanner
      agentId={c.activeAgent.id}
      agentName={c.activeAgent.name}
    />
  ) : c.availability === "offline" || c.availability === "unstable" ? (
    <OfflineBanner agentName={c.activeAgent?.name} availability={c.availability} />
  ) : null;
  const hasActiveWakeup =
    !!c.activeSessionId && wakeups.some((w) => w.status === "active" && !trailingWakeupIds.includes(w.id));
  const emptyEnterClass =
    activeTransition && !reduceMotion
      ? activeTransition === "next"
        ? "animate-chat-enter-next"
        : activeTransition === "prev"
          ? "animate-chat-enter-prev"
          : "animate-chat-enter-fade"
      : undefined;
  const conversation = (
    <ChatAnnotationContext.Provider value={annotation.scope}>
    <div
      ref={annotation.cardRef}
      {...annotation.captureProps}
      className="flex flex-1 flex-col min-h-0 @container"
    >
      {annotation.popup}
      {c.currentSession ? (
        <ChatSessionHeader
          leading={
            compactConversation ? (
              <IconButton
                label={t(($) => $.page.title)}
                tooltipSide="bottom"
                className="text-muted-foreground"
                onClick={backToList}
              >
                <ArrowLeft />
              </IconButton>
            ) : listCollapsed ? (
              <CollapsedNavTrigger />
            ) : undefined
          }
          session={c.currentSession}
          agent={c.activeAgent}
          onArchive={handleArchive}
          onUnarchive={dm.unarchive}
          onTogglePin={dm.togglePin}
          onMarkUnseen={dm.markUnseen}
          onOpenStatistics={() => dm.openStatistics(c.currentSession?.id ?? "")}
          renameRequest={renameRequest}
          autoCompactThresholdTokens={autoCompactTokens}
          onCompact={() => void c.handleSend("/compact")}
          onSetPreset={(name) =>
            // The server answers /preset without a session event: refetch so the picker shows the new choice.
            void c.handleSend(`/preset ${name}`).then((sent) => {
              if (sent && workspace) void qc.invalidateQueries({ queryKey: chatKeys.sessions(workspace.id) });
            })
          }
        />
      ) : !isCompact && !listCollapsed && c.activeSessionId ? (
        // Keep the 48px header band reserved while the active session row
        // resolves from the sessions query so the message area never drops
        // down when metadata lands. When `listCollapsed` is true, the desktop
        // wrapper below already renders a 48px `<PageHeader>` above `conversation`.
        <PageHeader leading={false} className="bg-background">
          {null}
        </PageHeader>
      ) : null}
      {c.showSkeleton ? (
        <ChatMessageSkeleton />
      ) : showsMessageList ? (
        <ChatMessageList
          key={c.activeSessionId}
          revealKey={c.activeSessionId}
          enterTransition={activeTransition}
          onQuoteMessage={quote}
          messages={c.messages}
          continuedFromSessionId={c.currentSession?.continued_from_session_id}
          continuedIntoSessionId={c.currentSession?.continued_into_session_id}
          sessionId={c.activeSessionId}
          entryLastReadAt={entryLastRead}
          forkedFromSessionId={c.currentSession?.forked_from_session_id}
          forkLastMessageId={c.currentSession?.fork_last_message_id}
          forkMessageCount={c.currentSession?.fork_message_count}
          sessions={c.sessionsLoaded ? c.sessions : undefined}
          pendingTask={c.pendingTask}
          availability={c.availability}
          hasOlderMessages={c.hasOlderMessages}
          isFetchingOlderMessages={c.isFetchingOlderMessages}
          onLoadOlderMessages={() => void c.fetchOlderMessages()}
          jumpToMessageId={urlSession === c.activeSessionId && !refetchingJump ? urlMessage : null}
          onJumpSettled={settleJump}
          onQuickAction={(action) => c.handleSend(action.prompt)}
          onEditQuickAction={(action) => c.insertIntoDraft(action.prompt)}
          quickActionsDisabled={
            !!c.pendingTaskId ||
            c.isSessionArchived ||
            c.isAgentArchived ||
            c.isAgentAccessRevoked ||
            !c.isAgentRuntimeBound ||
            c.noAgent
          }
          onRegenerateQuickActions={(message) =>
            c.activeSessionId
              ? regenerateQuickActions.mutateAsync({
                  sessionId: c.activeSessionId,
                  messageId: message.id,
                })
              : undefined
          }
          quickActionsPendingMessageId={quickActionsPending?.message_id ?? null}
          wakeups={wakeups}
          onTrailingWakeupsChange={setTrailingWakeupIds}
        />
      ) : (
        <div
          key={c.activeSessionId ?? "new"}
          className={cn("flex min-h-0 flex-1 flex-col overflow-hidden", emptyEnterClass)}
        >
          <EmptyState
            agent={c.activeAgent}
            hasSessions={c.sessions.length > 0}
            onPickPrompt={c.sendConversationStarter}
          />
        </div>
      )}

      <CollapsibleSlot slotKey="chat-status-banner" visible={statusBanner !== null}>
        {statusBanner}
      </CollapsibleSlot>

      <div className="px-4">
        <ChatAppRequests sessionId={c.activeSessionId} />
      </div>

      <ChatQueue
        tasks={queuedTasks}
        wakeups={wakeups}
        headStatus={c.pendingTask?.status}
        headSupplement={c.pendingTask?.head_supplement}
        onSteer={c.handleSteerQueuedTask}
        onStopAndSend={c.handleStopAndSendQueuedTask}
        sendNowDisabled={c.isAgentAccessRevoked}
        onEdit={c.handleEditQueuedTask}
        onRemove={c.handleRemoveQueuedTask}
        onClear={c.handleClearQueuedTasks}
      />

      <ChatInput
        {...dm.inputProps}
        restoreDraftRequest={c.restoreDraftRequest}
        quoteRequest={quoteRequest}
        onQuoteApplied={handleQuoteApplied}
        conversationStarterRequest={c.conversationStarterRequest}
        onConversationStarterApplied={c.handleConversationStarterApplied}
        draftInsertRequest={c.draftInsertRequest}
        onDraftInsertApplied={c.handleDraftInsertApplied}
        onRestoreDraftApplied={c.handleRestoreDraftApplied}
        uploadEnabled={c.uploadEnabled && !c.isAgentAccessRevoked}
        onStop={c.handleStop}
        isRunning={!!c.pendingTaskId}
        allowSubmitWhileRunning={c.pendingTask?.supports_queue === true}
        canSteerWhileRunning={c.pendingTask?.can_supplement}
        disabled={
          c.isAgentArchived ||
          c.isAgentAccessRevoked ||
          !c.isAgentRuntimeBound ||
          c.currentSession?.compacting === true
        }
        compacting={c.currentSession?.compacting === true}
        noAgent={c.noAgent}
        agentArchived={c.isAgentArchived}
        agentAccessRevoked={c.isAgentAccessRevoked}
        agentRuntimeRequired={!c.isAgentRuntimeBound}
        agentName={c.activeAgent?.name}
        slashSkills={c.slashSkills}
        projects={c.projects}
        projectId={c.activeProjectId}
        projectContextUnsupported={c.projectContextUnsupported}
        onProjectChange={changeProjectContext}
        isProjectUpdating={c.isProjectUpdating}
        focusRequest={c.focusInputRequest}
        annotationScope={annotation.input}
        composerStrip={hasActiveWakeup ? (
          <ChatWakeupStrip sessionId={c.activeSessionId} wakeups={wakeups} visibleWakeupIds={trailingWakeupIds} />
        ) : null}
      />
    </div>
    {dm.dialogs}
    </ChatAnnotationContext.Provider>
  );

  if (c.interactiveLoginRequired) return <InteractiveLoginBanner />;

  // Shift+Click on an issue mention, or Preview on its hover card, opens the
  // issue beside the conversation; the conversation narrows so both stay
  // whole. On a phone there is no room for two columns, so it floats instead.
  const conversationWithPeek = (
    <IssuePeekHost
      layout={isCompact ? "float" : "dock"}
      scopeLabel={tIssues(($) => $.peek.conversation_scope)}
    >
      <ChatPeekScope sessionId={c.activeSessionId} messages={c.messages} />
      {conversation}
    </IssuePeekHost>
  );
  // -- Compact: list / conversation toggle -----------------------------------
  if (isCompact) {
    if (compactConversation) {
      // An open session carries the way back in its own header; a new chat
      // has no session header yet, so it gets a bar of its own.
      return (
        <div
          ref={compactConversationRef}
          data-testid="compact-conversation"
          data-keyboard-open={keyboard ? "" : undefined}
          // Opaque while it overlays the shell box: the pause/trial banners above
          // the page would otherwise show through behind the session header.
          className={cn("flex flex-1 flex-col min-h-0", keyboard && "absolute inset-x-0 bg-background")}
          style={keyboard ? { bottom: keyboard.occludedBottom, height: keyboard.viewportHeight } : undefined}
        >
          {!c.currentSession && (
            <div className="flex h-12 shrink-0 items-center border-b px-2">
              <Button
                variant="ghost"
                size="sm"
                onClick={backToList}
                className="gap-1.5 text-muted-foreground"
              >
                <ArrowLeft className="h-4 w-4" />
                {t(($) => $.page.title)}
              </Button>
            </div>
          )}
          {conversationWithPeek}
        </div>
      );
    }
    return (
      <div className="flex flex-1 flex-col min-h-0">
        {listHeader}
        {noAgentPage ? (
          noAgentState
        ) : (
          <div className="min-h-0 flex-1 overflow-y-auto">{listBody}</div>
        )}
      </div>
    );
  }

  // -- Desktop: list column + conversation. The conversation pane appears only once
  // there is a chat target — an open thread or a new chat whose agent was just
  // picked via ⊕. With nothing selected there is no agent, so we show a neutral
  // prompt instead of an orphaned compose box. -------------------------------
  const hasTarget = !!c.activeSessionId || composingNew;
  return (
    <div className="flex min-h-0 flex-1">
      <ListColumn collapsed={listCollapsed} width="list">
        {listHeader}
        <div className="min-h-0 flex-1 overflow-y-auto">{listBody}</div>
      </ListColumn>
      <div className="flex h-full min-h-0 min-w-0 flex-1 flex-col">
        {listCollapsed && !c.currentSession && <PageHeader>{newChatButton}</PageHeader>}
        {hasTarget ? (
          conversationWithPeek
        ) : noAgentPage ? (
          noAgentState
        ) : (
          <div
            className={cn(
              "flex min-h-0 flex-1 flex-col items-center justify-center gap-3 text-muted-foreground",
              activeTransition && !reduceMotion && "animate-chat-enter-fade",
            )}
          >
            <MessageSquare className="h-10 w-10 text-faint-foreground" />
            <p className="text-body">{t(($) => $.page.select_prompt)}</p>
          </div>
        )}
      </div>
    </div>
  );
}
