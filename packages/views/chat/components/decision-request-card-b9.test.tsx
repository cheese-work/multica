import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { forwardRef } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { WorkspaceSlugProvider } from "@multica/core/paths";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useDecisionAnswerDraftStore } from "@multica/core/issues/stores/decision-answer-draft-store";
import { renderWithI18n } from "../../test/i18n";
import type { DecisionRequestCard as RequestCard } from "@multica/core/types";
import { DecisionRequestCard } from "./decision-request-card";

// Direction B v9 base (design/decision-card/approved/direction-b.html) with the CHE-13224 fixes: the change is above the fold,
// Approve with passkey and Reject are one click, the composer opens from a Comment / Discuss toggle, raw ids and JSON sit
// behind Technical details, decided cards are one block with no live buttons.

vi.mock("../../platform", () => ({ openExternal: vi.fn() }));
vi.mock("../../platform/local-directory", () => ({ isDesktopShell: () => false }));
vi.mock("../../navigation", async (importActual) => ({
  ...(await importActual<typeof import("../../navigation")>()),
  useOptionalNavigation: () => null,
  AppLink: ({ href, children, ...rest }: { href: string; children: React.ReactNode }) => <a href={href} {...rest}>{children}</a>,
}));
vi.mock("../../issues/components/issue-chip", () => ({
  IssueChip: ({ fallbackLabel, children }: { fallbackLabel?: string; children?: React.ReactNode }) => <span>{children ?? fallbackLabel}</span>,
  useChipIssue: () => undefined,
}));
vi.mock("../../issues/components/comment-mention-card", () => ({
  CommentMentionCard: ({ fallback }: { fallback: React.ReactNode }) => <>{fallback}</>,
}));
const signPasskeyChallenge = vi.hoisted(() => vi.fn());
vi.mock("@multica/core/auth/webauthn", () => ({ signPasskeyChallenge }));
const api = vi.hoisted(() => ({
  answerDecisionRequest: vi.fn(),
  listDecisionArtifacts: vi.fn(),
  getDecisionActionOutcome: vi.fn(),
  challengeDecisionAction: vi.fn(),
  approveDecisionAction: vi.fn(),
  rejectDecisionAction: vi.fn(),
}));
vi.mock("@multica/core/api", async (importActual) => ({ ...(await importActual<typeof import("@multica/core/api")>()), api }));
const memberRole = vi.hoisted(() => ({ current: "owner" as string }));
vi.mock("@multica/core/permissions", async (importActual) => ({
  ...(await importActual<typeof import("@multica/core/permissions")>()),
  useCurrentMember: () => ({ userId: "u1", role: memberRole.current, member: null, isLoading: false }),
}));
vi.mock("@multica/core/paths", async (importActual) => ({
  ...(await importActual<typeof import("@multica/core/paths")>()),
  useCurrentWorkspace: () => ({ id: "ws-1" }),
}));

// Stand-in for Tiptap: Mod+Enter submits, plain Enter only adds a line (the shortcut system's default).
type EditorProps = { defaultValue?: string; ariaLabel?: string; onUpdate?: (markdown: string) => void; onSubmit?: () => void };
vi.mock("./lazy-content-editor", () => ({
  LazyContentEditor: forwardRef(function MockEditor(props: EditorProps, ref) {
    let box: HTMLTextAreaElement | null = null;
    const handle = {
      hasActiveUploads: () => false,
      getMarkdown: () => box?.value ?? props.defaultValue ?? "",
      focus: () => box?.focus(),
    };
    if (typeof ref === "function") ref(handle as never);
    else if (ref) (ref as { current: unknown }).current = handle;
    return (
      <textarea
        ref={(node) => { box = node; }}
        aria-label={props.ariaLabel}
        defaultValue={props.defaultValue ?? ""}
        onChange={(event) => props.onUpdate?.(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === "Enter" && (event.ctrlKey || event.metaKey)) {
            event.preventDefault();
            props.onSubmit?.();
          }
        }}
      />
    );
  }),
}));

const change = {
  field: "workspace.context", target_id: "ws-1", keys: [] as string[], diff_kind: "text" as const,
  diff: [{ old_start: 1, new_start: 1, lines: ["-old rule", "+new rule"] }],
  after: "new rule", before_sha256: "b".repeat(64), after_sha256: "c".repeat(64), sha256: "e".repeat(64),
};
const action = { id: "action", action_type: "workspace.context.set", payload_sha256: "payload", config_change: change, owner_only: true };
const open: RequestCard = {
  id: "request", issue_id: "issue", issue_identifier: "CHE-3461", issue_title: "Sync", asking_agent_name: "x99-claude-gstack",
  ask: "Reopen CHE-3461 so the v0.8.0 sync can finish?\n\nIf you do nothing, CHE-3461 stays paused.",
  state: "open", created_at: "2026-11-11T06:20:00Z", action,
};
const decided = (state: string, extra: Partial<RequestCard> = {}): RequestCard => ({
  ...open, state: "answered", record_comment_id: "record", action: { ...action, state: state as never, config_change: undefined },
  answer: { state: "picked_up", answered_at: "2026-11-11T06:41:00Z", run: { id: "t", agent_name: "Sol" } },
  ...extra,
});

const view = (card: RequestCard) => renderWithI18n(
  <QueryClientProvider client={new QueryClient()}><WorkspaceSlugProvider slug="acme"><DecisionRequestCard card={card} /></WorkspaceSlugProvider></QueryClientProvider>,
);
const button = (name: string | RegExp) => screen.findByRole("button", { name });

describe("DecisionRequestCard direction B v9", () => {
  beforeEach(() => {
    sessionStorage.clear();
    memberRole.current = "owner";
    useDecisionAnswerDraftStore.setState({ drafts: {} });
    api.listDecisionArtifacts.mockResolvedValue([]);
    api.getDecisionActionOutcome.mockReset().mockResolvedValue({ id: "action", state: "pending" });
    api.answerDecisionRequest.mockReset().mockResolvedValue(undefined);
    api.challengeDecisionAction.mockReset().mockResolvedValue({ challenge_id: "ch" });
    api.approveDecisionAction.mockReset().mockResolvedValue({ id: "action", state: "executed" });
    api.rejectDecisionAction.mockReset().mockResolvedValue({ id: "action", state: "rejected" });
    signPasskeyChallenge.mockReset().mockResolvedValue({ id: "cred" });
  });

  it("shows the named change above the fold and keeps raw ids and digests behind Technical details", async () => {
    view({ ...open, action: { ...action, config_change: { ...change, meta: { target_name: "Acme workspace" } } } });
    const viewer = await screen.findByTestId("config-change-viewer");
    const ask = screen.getByTestId("decision-request-ask");
    expect(ask.compareDocumentPosition(viewer) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(viewer).toHaveTextContent("Workspace context");
    expect(screen.getByTestId("config-change-target")).toHaveTextContent("Target: Acme workspace");
    expect(screen.getByRole("list", { name: "Changes to Workspace context" })).toHaveTextContent("old rule");
    expect(screen.getByRole("list", { name: "Changes to Workspace context" })).toHaveTextContent("new rule");
    // Nothing raw above the fold: no slug, no target id, no digest, no JSON.
    expect(viewer).not.toHaveTextContent("workspace.context.set");
    expect(screen.getByTestId("decision-request-card").textContent).not.toMatch(/workspace\.context\.set|ws-1|e{64}|\{\s*"/);
    const technical = screen.getByRole("button", { name: "Technical details" });
    expect(technical).toHaveAttribute("aria-expanded", "false");
    await userEvent.setup().click(technical);
    expect(technical).toHaveAttribute("aria-expanded", "true");
    expect(viewer).toHaveTextContent("ws-1");
    expect(viewer).toHaveTextContent(change.sha256);
  });

  it("shows no target line instead of a raw id when the server named no target", async () => {
    view(open);
    const viewer = await screen.findByTestId("config-change-viewer");
    expect(screen.queryByTestId("config-change-target")).toBeNull();
    expect(viewer).not.toHaveTextContent("ws-1");
  });

  it("offers one primary Approve with passkey, a secondary Reject and a Comment / Discuss toggle, with no radio choice", async () => {
    view(open);
    const approve = await button("Approve with passkey");
    expect(approve.querySelector("svg.icon-key-round")).not.toBeNull();
    expect(approve).toHaveAttribute("data-variant", "default");
    const reject = await button("Reject");
    expect(reject).toHaveAttribute("data-variant", "outline");
    expect(await button("Comment / Discuss")).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByRole("radio")).toBeNull();
    expect(screen.queryByRole("radiogroup")).toBeNull();
    // Exactly one primary call to action while the composer is closed.
    expect(screen.getAllByTestId("decision-primary-cta")).toHaveLength(1);
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("approves in one click with the passkey, sending the digest of the shown preview", async () => {
    const user = userEvent.setup();
    view(open);
    await waitFor(async () => expect(await button("Approve with passkey")).toBeEnabled());
    await user.click(await button("Approve with passkey"));
    await waitFor(() => expect(api.approveDecisionAction).toHaveBeenCalledOnce());
    expect(signPasskeyChallenge).toHaveBeenCalledOnce();
    expect(api.approveDecisionAction).toHaveBeenCalledWith("action", expect.objectContaining({ payload_sha256: "payload", preview_sha256: change.sha256 }));
    expect(api.rejectDecisionAction).not.toHaveBeenCalled();
    // The outcome is in; the card (still open until its own refresh) offers no more buttons.
    expect(await screen.findByRole("status")).toHaveTextContent("Applied");
    expect(screen.queryByRole("button", { name: "Approve with passkey" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Comment / Discuss" })).toBeNull();
  });

  it("rejects in one click without a passkey", async () => {
    const user = userEvent.setup();
    view(open);
    await waitFor(async () => expect(await button("Reject")).toBeEnabled());
    await user.click(await button("Reject"));
    await waitFor(() => expect(api.rejectDecisionAction).toHaveBeenCalledWith("action"));
    expect(signPasskeyChallenge).not.toHaveBeenCalled();
    expect(api.approveDecisionAction).not.toHaveBeenCalled();
  });

  it("opens the composer from Comment / Discuss; an empty send focuses it, a written one sends the message", async () => {
    const user = userEvent.setup();
    view(open);
    await user.click(await button("Comment / Discuss"));
    expect(screen.getByRole("button", { name: "Comment / Discuss" })).toHaveAttribute("aria-expanded", "true");
    const box = screen.getByRole("textbox", { name: "Message" });
    expect(screen.getAllByTestId("decision-primary-cta")).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Send comment" }));
    expect(box).toHaveFocus();
    expect(api.answerDecisionRequest).not.toHaveBeenCalled();
    await user.type(box, "Is CI green yet?");
    await user.click(screen.getByRole("button", { name: "Send comment" }));
    await waitFor(() => expect(api.answerDecisionRequest).toHaveBeenCalledOnce());
    expect(api.answerDecisionRequest).toHaveBeenCalledWith("request", expect.objectContaining({ text: "Is CI green yet?" }));
    expect(api.answerDecisionRequest.mock.calls[0]![1].option).toBeUndefined();
    expect(api.approveDecisionAction).not.toHaveBeenCalled();
  });

  it("sends the comment on Mod+Enter and never approves from the composer", async () => {
    const user = userEvent.setup();
    view(open);
    await user.click(await button("Comment / Discuss"));
    const box = screen.getByRole("textbox", { name: "Message" });
    await user.type(box, "Looks fine{Control>}{Enter}{/Control}");
    await waitFor(() => expect(api.answerDecisionRequest).toHaveBeenCalledOnce());
    expect(api.challengeDecisionAction).not.toHaveBeenCalled();
    expect(api.approveDecisionAction).not.toHaveBeenCalled();
  });

  it("keeps the unsent comment across an unmount, with the composer open, until it is sent or discarded", async () => {
    const user = userEvent.setup();
    const { unmount } = view(open);
    await user.click(await button("Comment / Discuss"));
    await user.type(screen.getByRole("textbox", { name: "Message" }), "half a thought");
    unmount();
    view(open);
    expect(await screen.findByRole("textbox", { name: "Message" })).toHaveValue("half a thought");
    expect(screen.getByRole("button", { name: "Comment / Discuss" })).toHaveAttribute("aria-expanded", "true");
  });

  it("offers a person who may not approve Reject and Comment / Discuss only", async () => {
    memberRole.current = "member";
    view(open);
    expect(await button("Reject")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Approve with passkey" })).toBeNull();
    expect(screen.queryByTestId("decision-primary-cta")).toBeNull();
  });

  describe("decided cards collapse to one block with the state as icon and word", () => {
    it.each([
      ["approved and applied", decided("executed"), "approved", "Approved", "Applied."],
      ["approved but not applied", decided("failed"), "approved", "Approved", "Not applied."],
      ["rejected", decided("rejected"), "rejected", "Rejected", "Nothing ran."],
    ])("%s", async (_name, card, state, word, effect) => {
      api.getDecisionActionOutcome.mockResolvedValue({ id: "action", state: card.action!.state });
      view(card);
      expect(screen.getByTestId("decision-request-card")).toHaveAttribute("data-state", state);
      const toggle = screen.getByTestId("decision-request-fold-toggle");
      expect(toggle).toHaveAttribute("aria-expanded", "false");
      expect(toggle).toHaveTextContent(word);
      expect(toggle).toHaveTextContent("Reopen CHE-3461 so the v0.8.0 sync can finish?");
      expect(toggle.querySelector("svg.icon")).not.toBeNull();
      expect(screen.getByTestId("decision-request-effect")).toHaveTextContent(effect);
      expect(screen.getByTestId("decision-request-meta")).toHaveTextContent("11 Nov 2026, 13:20 ICT");
      expect(screen.getByTestId("decision-request-meta")).toHaveTextContent("x99-claude-gstack");
      expect(screen.queryByRole("radiogroup")).toBeNull();
      expect(screen.queryByTestId("decision-request-answer")).toBeNull();
      expect(screen.queryByRole("button", { name: "Approve with passkey" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
    });

    it("renders the open state without a fold", async () => {
      view(open);
      expect(screen.getByTestId("decision-request-card")).toHaveAttribute("data-state", "open");
      expect(screen.queryByTestId("decision-request-fold-toggle")).toBeNull();
      expect(screen.queryByTestId("decision-request-effect")).toBeNull();
    });
  });

  // CHE-13005: a card whose action already left pending never shows a live Approve or Reject, whatever the card state says.
  describe("action buttons lock once the action is not pending", () => {
    it.each([
      ["executed", "open"],
      ["failed", "open"],
      ["rejected", "open"],
      ["expired", "open"],
      ["executed", "answered"],
    ])("an %s action on a %s card has no Approve, no Reject and no composer", async (state, cardState) => {
      api.getDecisionActionOutcome.mockResolvedValue({ id: "action", state });
      view({ ...open, state: cardState as never, action: { ...action, state: state as never, config_change: undefined } });
      await waitFor(() => expect(api.getDecisionActionOutcome).toHaveBeenCalled());
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(screen.queryByRole("button", { name: "Approve with passkey" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Comment / Discuss" })).toBeNull();
      expect(screen.queryByTestId("decision-action-approve")).toBeNull();
      // Nor a generic answer editor or Send button for a request whose action is already decided.
      expect(screen.queryByRole("textbox")).toBeNull();
      expect(screen.queryByRole("button", { name: /^Send/ })).toBeNull();
    });

    it("keeps an unsent comment as a kept draft, not an editor, once the action is decided", async () => {
      useDecisionAnswerDraftStore.getState().setDraft("request", { option: "", text: "my unsent note" });
      api.getDecisionActionOutcome.mockResolvedValue({ id: "action", state: "executed" });
      view({ ...open, state: "open", action: { ...action, state: "executed" as never, config_change: undefined } });
      expect(await screen.findByTestId("decision-request-kept-draft")).toHaveTextContent("my unsent note");
      expect(screen.queryByRole("textbox")).toBeNull();
    });

    it("hides the standalone Approve and Reject when the card reports the action as applied but the outcome read lags", async () => {
      api.getDecisionActionOutcome.mockResolvedValue({ id: "action", state: "pending" });
      view({ ...open, state: "open", action: { ...action, state: "executed" as never, config_change: undefined } });
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(screen.queryByTestId("decision-action-approve")).toBeNull();
      expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
    });
  });

  it("cuts a proposal stored before the rollout back to its lead: no slug, no repeated diff, no raw parameters", async () => {
    const legacy = "**Proposed action**\n**Pause an agent**\nStops the agent taking new work.\n`agent.pause` version 1 on [Issue](mention://issue/issue)\n\n**Before → after**\n```text\nScheduling: Running → Paused\n```\n\n**Parameters**\n```json\n{\n  \"agent_id\": \"0a1b2c3d-1111-4222-8333-444455556666\"\n}\n```\n\n**Agent's note (not verified)**\n> because";
    view({ ...open, ask: legacy, action: { ...action, config_change: undefined } });
    const ask = await screen.findByTestId("decision-request-ask");
    expect(ask).toHaveTextContent("Pause an agent");
    expect(ask.textContent).not.toMatch(/agent\.pause|Before → after|Parameters|0a1b2c3d|\{/);
    expect(screen.getByTestId("decision-request-agent-note")).toHaveTextContent("because");
  });

  it("says what Send comment does before it is pressed", async () => {
    view(open);
    await userEvent.setup().click(await button("Comment / Discuss"));
    expect(screen.getByText("Sending records your message as the answer. It closes this request without approving it.")).toBeInTheDocument();
  });

  it("never shows a raw id or action slug on a closed card, even with no issue identifier", async () => {
    view({ ...decided("executed"), issue_identifier: "", issue_title: "", issue_id: "0a1b2c3d-1111-4222-8333-444455556666" });
    await userEvent.setup().click(screen.getByTestId("decision-request-fold-toggle"));
    const text = screen.getByTestId("decision-request-card").textContent ?? "";
    expect(text).not.toMatch(/[0-9a-f]{8}-[0-9a-f]{4}-/);
    expect(text).not.toContain("workspace.context.set");
  });
});
