import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { I18nProvider } from "@multica/core/i18n/react";
import type { AgentRuntime, ChatSession } from "@multica/core/types";
import enChat from "../../locales/en/chat.json";
import enCommon from "../../locales/en/common.json";

const mutate = vi.hoisted(() => vi.fn());
const mutationState = vi.hoisted(() => ({ error: null as Error | null }));
const listRuntimes = vi.hoisted(() => vi.fn());

vi.mock("@multica/core/chat/mutations", () => ({
  useSetChatSessionRuntime: () => ({ mutate, error: mutationState.error }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/api", () => ({ api: { listRuntimes } }));

import { ChatRuntimePicker } from "./chat-runtime-picker";

const rt = (id: string, name: string, status: "online" | "offline", provider = "claude") =>
  ({ id, name, status, provider, custom_name: null }) as unknown as AgentRuntime;

function session(overridden: boolean): ChatSession {
  return {
    id: "s-1", workspace_id: "ws-1", agent_id: "a-1", creator_id: "u-1", title: "t",
    status: "active", has_unread: false, created_at: "", updated_at: "",
    runtime_override_id: overridden ? "r-alpha" : null,
    effective_runtime: {
      id: overridden ? "r-alpha" : "r-home",
      name: overridden ? "alpha-claude" : "base-claude",
      host: overridden ? "Laptop" : "Server",
      status: "online", provider: "claude", overridden,
    },
  };
}

function renderPicker(s: ChatSession) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider locale="en" resources={{ en: { chat: enChat, common: enCommon } }}>
        <ChatRuntimePicker session={s} />
      </I18nProvider>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  mutationState.error = null;
  mutate.mockReset();
  listRuntimes.mockReset();
});

describe("ChatRuntimePicker", () => {
  // RT-12133-08 part 3 / 3c: the busy refusal shows the way out in the pill.
  it("shows the switch error next to the pill", () => {
    listRuntimes.mockResolvedValue([]);
    mutationState.error = new Error("a turn is still in flight for this chat. Cancel the queued turn, then switch.");
    renderPicker(session(true));
    expect(screen.getByRole("alert")).toHaveTextContent("Cancel the queued turn, then switch.");
  });

  // RT-12133-10: a null effective runtime (malformed server value) renders nothing.
  it("renders nothing for a null effective runtime", () => {
    const { container } = renderPicker({ ...session(false), effective_runtime: null });
    expect(container).toBeEmptyDOMElement();
  });

  it("renders nothing when the server reports no effective runtime", () => {
    const s = { ...session(false), effective_runtime: undefined };
    const { container } = renderPicker(s);
    expect(container).toBeEmptyDOMElement();
  });

  it("shows the host and no override badge on the default runtime", () => {
    listRuntimes.mockResolvedValue([]);
    renderPicker(session(false));
    expect(screen.getByRole("button", { name: "Runtime" })).toHaveTextContent("Server · base-claude");
    expect(screen.queryByText("override")).not.toBeInTheDocument();
  });

  it("keeps the full runtime label as the tooltip and marks an override with a dot when the label is collapsed", () => {
    listRuntimes.mockResolvedValue([]);
    renderPicker(session(true));
    const trigger = screen.getByRole("button", { name: "Runtime" });
    expect(trigger).toHaveAttribute("title", "Laptop · alpha-claude");
    expect(screen.getByText("Laptop · alpha-claude")).toHaveClass("hidden", "@4xl:inline");
    expect(screen.getByTestId("runtime-override-dot")).toHaveAttribute("aria-hidden", "true");
  });

  it("shows no override dot on the default runtime", () => {
    listRuntimes.mockResolvedValue([]);
    renderPicker(session(false));
    expect(screen.queryByTestId("runtime-override-dot")).not.toBeInTheDocument();
  });

  it("badges an override, lists same-provider runtimes, switches and resets", async () => {
    listRuntimes.mockResolvedValue([
      rt("r-home", "base-claude", "online"),
      rt("r-alpha", "alpha-claude", "online"),
      rt("r-off", "off-claude", "offline"),
      rt("r-codex", "other-codex", "online", "codex"),
    ]);
    renderPicker(session(true));
    expect(screen.getByRole("button", { name: "Runtime" })).toHaveTextContent("Laptop · alpha-claude");
    expect(screen.getByText("override")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Runtime" }));
    expect(await screen.findByRole("menuitem", { name: /base-claude/ })).toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: /other-codex/ })).not.toBeInTheDocument();
    expect(screen.getByRole("menuitem", { name: /off-claude/ })).toHaveAttribute("aria-disabled", "true");

    fireEvent.click(screen.getByRole("menuitem", { name: /base-claude/ }));
    expect(mutate).toHaveBeenCalledWith({ sessionId: "s-1", runtimeId: "r-home" });

    fireEvent.click(screen.getByRole("button", { name: "Runtime" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Reset to default" }));
    expect(mutate).toHaveBeenLastCalledWith({ sessionId: "s-1", runtimeId: null });
  });
});
