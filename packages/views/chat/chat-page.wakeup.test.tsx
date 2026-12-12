// @vitest-environment jsdom

import { StrictMode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import type { Agent } from "@multica/core/types";
import { useChatStore } from "@multica/core/chat";
import { chatKeys } from "@multica/core/chat/queries";
import { I18nProvider } from "@multica/core/i18n/react";
import enCommon from "../locales/en/common.json";
import enChat from "../locales/en/chat.json";
import enSearch from "../locales/en/search.json";
import {
  NavigationProvider,
  type NavigationAdapter,
} from "../navigation";

const TEST_RESOURCES = { en: { common: enCommon, chat: enChat, search: enSearch } };
const mockSignIn = vi.hoisted(() => vi.fn());

vi.mock("../auth/use-logout", () => ({ useLogout: () => mockSignIn }));

const lastMessageListProps = vi.hoisted(() => ({
  current: null as null | { revealKey?: string | null; enterTransition?: string | null },
}));
const mockArchiveOutcome = vi.hoisted(() => ({
  current: { moved: false } as
    | { moved: false }
    | { moved: true; targetSessionId: string; direction: "next" | "prev" }
    | { moved: true; targetSessionId: null; direction: null },
}));
const mockHasMessages = vi.hoisted(() => ({ current: false }));
const mockAdvanceSelectionAfterArchive = vi.hoisted(() =>
  vi.fn(() => {
    const outcome = mockArchiveOutcome.current;
    if (outcome.moved) mockSetActiveSession(outcome.targetSessionId);
    return outcome;
  }),
);
const mockArchiveSession = vi.hoisted(() => vi.fn());
const mockSelectSession = vi.hoisted(() => vi.fn());

const bottom = vi.hoisted(() => ({ change: (_value: boolean) => {} }));
vi.mock("react-virtuoso", () => ({ Virtuoso: ({data, itemContent, computeItemKey, atBottomStateChange}: any) => {
  bottom.change = atBottomStateChange;
  return <div>{data.map((item: any, i: number) => <div key={computeItemKey(i,item)}>{itemContent(i,item)}</div>)}</div>;
}}));
vi.mock("./components/chat-input", () => ({
  ChatInput: ({ disabled, compacting, composerStrip }: { disabled?: boolean; compacting?: boolean; composerStrip?: React.ReactNode }) => (
    <div data-disabled={String(!!disabled)} data-compacting={String(!!compacting)}>
      <div data-testid="mock-composer-strip">{composerStrip}</div>
      chat-input
    </div>
  ),
}));
vi.mock("./components/chat-thread-list", () => ({
  ChatThreadList: ({
    activeSessionId,
    onSelectSession,
    onArchive,
  }: {
    activeSessionId: string | null;
    onSelectSession: (s: { id: string; agent_id: string }) => void;
    onArchive: (s: { id: string; agent_id: string }) => void;
  }) => (
    <div>
      <button
        type="button"
        onClick={() => onSelectSession({ id: "session-9", agent_id: "agent-9" })}
      >
        select-thread
      </button>
      <button
        type="button"
        onClick={() =>
          onArchive({ id: activeSessionId ?? "session-1", agent_id: "agent-1" })
        }
      >
        archive-active-thread
      </button>
    </div>
  ),
}));
const mockCurrentSession = vi.hoisted(() => ({
  current: null as { id: string; agent_id: string } | null,
}));

vi.mock("./components/chat-session-header", () => ({
  // The compact back button is the header's `leading` slot.
  ChatSessionHeader: ({
    leading,
    session,
    onArchive,
  }: {
    leading?: React.ReactNode;
    session: { id: string; agent_id: string };
    onArchive?: (s: { id: string; agent_id: string }) => void;
  }) => (
    <div>
      chat-session-header
      {leading}
      {onArchive && (
        <button type="button" onClick={() => onArchive(session)}>
          archive-from-header
        </button>
      )}
    </div>
  ),
}));
// Archive goes through the DM surface, which waits for the server before it
// calls the page's `onArchived`; the stub records the call and settles at once.
vi.mock("./components/use-dm-session-surface", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./components/use-dm-session-surface")>();
  return {
    ...actual,
    useDmSessionSurface: (options: Parameters<typeof actual.useDmSessionSurface>[0]) => ({
      ...actual.useDmSessionSurface(options),
      archive: async (session: Parameters<typeof options.onArchived>[0]) => {
        mockArchiveSession(session.id);
        options.onArchived(session);
        return true;
      },
    }),
  };
});
vi.mock("./components/chat-empty-state", () => ({
  EmptyState: () => <div>chat-empty-state</div>,
}));
vi.mock("./components/new-chat-button", () => ({
  NewChatButton: ({ onStart }: { onStart: (agent: null) => void }) => (
    <button type="button" onClick={() => onStart(null)}>
      new-chat
    </button>
  ),
}));
vi.mock("./components/offline-banner", () => ({
  OfflineBanner: () => null,
}));
vi.mock("./components/no-agent-banner", () => ({
  NoAgentBanner: () => null,
}));
vi.mock("../common/app-requests", () => ({
  ChatAppRequests: () => null,
}));
vi.mock("./components/archived-agent-banner", () => ({
  ArchivedAgentBanner: () => null,
}));
const DESKTOP = 1440;
const layout = vi.hoisted(() => ({ width: 1440 }));
vi.mock("@multica/ui/hooks/use-mobile", () => ({
  useIsMobile: () => layout.width < 768,
  useIsCompact: () => layout.width < 768,
}));
vi.mock("@multica/core/paths", () => ({
  useRequiredWorkspaceSlug: () => "acme",
  useWorkspaceSlug: () => "acme",
  useCurrentWorkspace: () => ({ settings: {} }),
  useWorkspacePaths: () => ({ chat: () => "/acme/chat" }),
}));
vi.mock("@multica/core/hooks", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/hooks")>()),
  useWorkspaceId: () => "ws-1",
}));
const platformWorkspace = vi.hoisted(() => ({ slug: "acme" }));
vi.mock("@multica/core/platform", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/platform")>()),
  getCurrentSlug: () => platformWorkspace.slug,
}));

const availableAgentsRef = vi.hoisted(() => ({ current: [] as Agent[] }));
const agentsSettledRef = vi.hoisted(() => ({ current: true }));
const interactiveLoginRequiredRef = vi.hoisted(() => ({ current: false }));
const messagesLoadedRef = vi.hoisted(() => ({ current: true }));
const mockStartNewChat = vi.hoisted(() => vi.fn());
const mockToastError = vi.hoisted(() => vi.fn());
// Spy over the REAL store's setter (wired in beforeEach). The page's effects
// run against a real Zustand store: a hand-rolled store mock cannot reproduce
// the ordering between a store update, the router publishing a URL, and the
// effects that reconcile the two (CHE-1755 ENG-11).
const mockSetActiveSession = vi.hoisted(() => vi.fn());

vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: mockToastError },
}));

vi.mock("@multica/core/chat", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@multica/core/chat")>();
  const data = new Map<string, string>();
  actual.registerChatStore(
    actual.createChatStore({
      storage: {
        getItem: (k) => data.get(k) ?? null,
        setItem: (k, v) => void data.set(k, v),
        removeItem: (k) => void data.delete(k),
      },
    }),
  );
  return actual;
});

vi.mock("./components/use-chat-controller", async () => {
  const { useChatStore } = await import("@multica/core/chat");
  return {
    useChatController: () => {
      const activeSession = useChatStore((state) => state.activeSessionId);
      return {
      wsId: "ws-1",
      user: { id: "user-1" },
      agents: availableAgentsRef.current,
      availableAgents: availableAgentsRef.current,
      agentsSettled: agentsSettledRef.current,
      sessions: [],
      interactiveLoginRequired: interactiveLoginRequiredRef.current,
      activeSessionId: activeSession,
      selectedAgentId: null,
      // session-9 is the DM whose transcript ends with a "continued into" link.
      currentSession: mockCurrentSession.current ?? (activeSession === "session-9"
        ? { id: "session-9", continued_into_session_id: "session-10" }
        : activeSession === "session-compacting"
          ? { id: "session-compacting", compacting: true }
          : activeSession === "session-empty"
            ? { id: "session-empty" }
            : null),
      isSessionArchived: false,
      isAgentArchived: false,
      isAgentRuntimeBound: true,
      activeAgent: availableAgentsRef.current[0] ?? null,
      noAgent: false,
      availability: "online",
      messages: [{ id: "m1", chat_session_id: "session-1", role: "assistant", task_id: "t1", content: "Final report", created_at: "2026-10-29T10:00:00Z" }],
      pendingTask: null,
      pendingTaskId: null,
      showSkeleton: false,
      messagesLoaded: messagesLoadedRef.current,
      hasMessages: mockHasMessages.current,
      hasOlderMessages: false,
      isFetchingOlderMessages: false,
      fetchOlderMessages: vi.fn(),
      restoreDraftRequest: null,
      handleRestoreDraftConsumed: vi.fn(),
      focusInputRequest: 0,
      handleSend: vi.fn(),
      handleStop: vi.fn(),
      handleUploadFile: vi.fn(),
      handleNewChat: () => mockSetActiveSession(null),
      handleStartNewChat: mockStartNewChat,
      // Like the real controller: selecting publishes the session to the store.
      handleSelectSession: (session: { id: string }) => {
        mockSelectSession(session);
        mockSetActiveSession(session.id);
      },
      advanceSelectionAfterArchive: mockAdvanceSelectionAfterArchive,
      archiveSession: mockArchiveSession,
      setActiveSession: mockSetActiveSession,
      setSelectedAgentId: vi.fn(),
      };
    },
  };
});

import { ChatPage } from "./chat-page";

const agent: Agent = {
  id: "agent-1",
  workspace_id: "ws-1",
  runtime_id: "runtime-1",
  name: "Lambda",
  description: "",
  instructions: "",
  avatar_url: null,
  runtime_mode: "local",
  runtime_config: {},
  custom_args: [],
  visibility: "workspace",
  permission_mode: "public_to",
  invocation_targets: [{ target_type: "workspace", target_id: null }],
  status: "idle",
  max_concurrent_tasks: 1,
  model: "",
  owner_id: "user-2",
  skills: [],
  created_at: "2026-05-28T00:00:00Z",
  updated_at: "2026-05-28T00:00:00Z",
  archived_at: null,
  archived_by: null,
};

function renderPage(search: string, { strict = false } = {}) {
  const replace = vi.fn();
  let navigation: NavigationAdapter = {
    push: vi.fn(),
    replace,
    back: vi.fn(),
    pathname: "/acme/chat",
    searchParams: new URLSearchParams(search),
    hash: "",
    getShareableUrl: (path) => path,
  };
  // A fresh element per render — reusing one element object lets React bail
  // out of re-rendering, which would make the rerender-based tests vacuous.
  // ChatPage reads the client-only quick-actions pending marker via useQuery,
  // so the page needs a QueryClient like it has in the real app shell.
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  qc.setQueryData(chatKeys.wakeups("session-1"), [{ id: "w1", title: "Report", instruction: "Report", status: "active", kind: "at", source_task_id: "t1", chat_session_id: "session-1", fire_at: "2027-01-01T00:00:00Z", expires_at: "2027-01-01T00:00:00Z", created_at: "2026-10-29T10:00:00Z" }]);
  const makeUi = () => {
    const page = (
      <QueryClientProvider client={qc}>
        <I18nProvider locale="en" resources={TEST_RESOURCES}>
          <NavigationProvider value={navigation}>
            <ChatPage />
          </NavigationProvider>
        </I18nProvider>
      </QueryClientProvider>
    );
    return strict ? <StrictMode>{page}</StrictMode> : page;
  };
  const view = render(makeUi());
  return {
    replace,
    qc,
    unmount: view.unmount,
    rerender: (
      { pathname, search }: { pathname?: string; search?: string } = {},
    ) => {
      navigation = {
        ...navigation,
        pathname: pathname ?? navigation.pathname,
        searchParams:
          search === undefined ? navigation.searchParams : new URLSearchParams(search),
      };
      view.rerender(makeUi());
    },
  };
}

// Seed the real store without going through the spied setter.
const seedSession = (id: string | null) =>
  useChatStore.setState({ activeSessionId: id });

beforeEach(() => {
  interactiveLoginRequiredRef.current = false;
  messagesLoadedRef.current = true;
  vi.clearAllMocks();
  mockSetActiveSession.mockImplementation((id: string | null) =>
    useChatStore.getState().setActiveSession(id),
  );
  seedSession(null);
  availableAgentsRef.current = [agent];
  agentsSettledRef.current = true;
  platformWorkspace.slug = "acme";
  layout.width = DESKTOP;
  lastMessageListProps.current = null;
  mockArchiveOutcome.current = { moved: false };
  mockHasMessages.current = false;
  mockCurrentSession.current = null;
});

describe("ChatPage trailing wakeup", () => {
  it("hands the wakeup pill to the composer so it shares one row with the comment chip", async () => {
    mockHasMessages.current = true;
    mockCurrentSession.current = { id: "session-1", agent_id: "agent-1" };
    seedSession("session-1");
    renderPage("session=session-1");
    const slot = await screen.findByTestId("mock-composer-strip");
    await waitFor(() => expect(within(slot).getByText(/Waiting: Report/)).toBeInTheDocument());
    expect(document.querySelector("[data-slot='chat-wakeup-slot']")).toBeNull();
  });

  it("hides the sticky strip at the live end and restores it when scrolling away", async () => {
    mockHasMessages.current = true;
    mockCurrentSession.current = { id: "session-1", agent_id: "agent-1" };
    seedSession("session-1");
    renderPage("session=session-1");
    await waitFor(() => expect(screen.getByText(/Waiting: Report/)).toBeInTheDocument());
    act(() => bottom.change(true));
    await waitFor(() => expect(screen.queryByText(/Waiting: Report/)).not.toBeInTheDocument());
    expect(screen.getByText(/Will report back: Report/)).toBeInTheDocument();
    act(() => bottom.change(false));
    await waitFor(() => expect(screen.getByText(/Waiting: Report/)).toBeInTheDocument());
  });
});
