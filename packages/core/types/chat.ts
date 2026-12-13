import type { AgentTask } from "./agent";

/** A user's pinned "quick agent" for the Chat list top bar. */
export interface ChatPinnedAgent {
  agent_id: string;
  position: number;
}

/**
 * Kind of a chat message. Additive (MUL-4351): the server always sends a
 * concrete value, but treat a missing/unknown value as "message" so an older
 * server or a future kind never breaks rendering.
 * - "message"     — an ordinary user/assistant message.
 * - "no_response" — a completed direct-chat turn that produced no text reply.
 * - "onboarding_kickoff" — a product-authored opening input that is sent to
 *   Mika but never rendered as a member message.
 * - "onboarding_opening" — Mika's reply to the kickoff; chat renders the
 *   onboarding starter cards under it instead of quick-action chips.
 * - "wakeup" — the input of a turn a chat wakeup started. Its content is
 *   withheld; chat renders a divider naming the wakeup (`wakeup_id`).
 */
export type ChatMessageKind =
  | "message"
  | "no_response"
  | "onboarding_kickoff"
  | "onboarding_opening"
  | "continuation_summary"
  | "compaction_summary"
  | "compact_notice"
  | "model_change_notice"
  | "decision_request"
  | "decision_cancel_notice"
  | "decision_reference"
  | "wakeup";

/**
 * A concise follow-up offered by an assistant reply. `label` is rendered in
 * the UI while `prompt` is the full text sent back to the agent. At most one
 * action should be primary; clients still render safely if an older or future
 * server sends more than one.
 */
export interface ChatQuickAction {
  label: string;
  prompt: string;
  primary?: boolean;
}

/**
 * Client-only marker (never persisted, never fetched) that the identified
 * turn's quick-actions supplement is still in flight — drives the pill
 * skeleton between chat:done and chat:quick_actions.
 */
export interface ChatQuickActionsPendingState {
  message_id: string;
  task_id: string;
  /**
   * Absolute epoch-ms deadline after which a client gives up waiting for the
   * chat:quick_actions supplement and clears this marker. Stored on the marker
   * (not as a component timer) so switching chat surfaces — which unmounts and
   * remounts the timeout hook — resumes the SAME deadline instead of re-arming
   * a fresh window each time (MUL-5149 review).
   */
  expires_at: number;
}

/**
 * Client-only signal (never persisted, never fetched) that an explicit refresh's
 * background regeneration FAILED — the daemon suggestion pass never completed, so
 * the turn's pills are unchanged. Set by the realtime layer off a failed
 * chat:quick_actions and consumed once by a view to toast "couldn't refresh"
 * before clearing itself. `at` is a per-event nonce so a second failure re-fires
 * even when the message_id repeats (MUL-5149 review).
 */
export interface ChatQuickActionsFailureState {
  message_id: string;
  at: number;
}

/** Preview of a session's most recent message, for the IM-style list. */
export interface ChatLastMessage {
  /** Message identity lets an open detail detect a missed realtime update. */
  id?: string;
  /** Task identity distinguishes a reply from an earlier queued turn. */
  task_id?: string;
  /** One-line preview with code fences and Markdown markers removed, whitespace
   * collapsed, and a cap of 256 Unicode code points. */
  content: string;
  role: "user" | "assistant";
  created_at: string;
  /** Present when the last message is a failed assistant reply. */
  failure_reason?: string | null;
  /** "message" (default) or "no_response". Optional for older servers. */
  message_kind?: ChatMessageKind;
}

export interface ChatChannelSource {
  channel_type: string;
  installation_id: string;
  route_revision: number;
}

/** How long the oldest visible thing Cheese owes in a DM has waited. `none` = nothing owed. */
/** One chain's attention projection, as returned by the DM attention actions. */
export interface ChatAttentionView {
  root_id: string;
  canonical_id: string;
  stale_level: ChatStaleLevel;
  attention_source: ChatAttentionSource | null;
  attention_since: string | null;
  counts: Record<string, number>;
  keys: string[];
  next_change_at: string | null;
}

/** Result of "Xong tất cả" and its undo: the batch id and the chains' new projections. */
export interface ChatAttentionBatch {
  batch_id: string;
  attention: ChatAttentionView[];
}

export type ChatStaleLevel = "none" | "fresh" | "yellow" | "red";

/** The kind of the oldest visible obligation in a DM. */
export type ChatAttentionSource = "ask" | "later" | "unseen" | "decision";

/** The runtime a chat session currently sends to (CHE-12133). */
export interface ChatEffectiveRuntime {
  id: string;
  name: string;
  host: string;
  status: string;
  provider: string;
  /** True when the session's own override is in effect rather than the agent's runtime. */
  overridden: boolean;
}

export interface ChatSession {
  forked_from_session_id?: string | null;
  /** The last copied message of a fork child; the divider sits below it. */
  fork_last_message_id?: string | null;
  /** The source message a fork copied up to; the source DM lists the fork under it. */
  fork_source_message_id?: string | null;
  fork_message_count?: number | null;
  continued_into_session_id?: string | null;
  continued_from_session_id?: string | null;
  id: string;
  workspace_id: string;
  agent_id: string;
  creator_id: string;
  /** Durable project context for every turn in this session. Null when the
   *  conversation uses workspace context only; optional for older servers. */
  project_id?: string | null;
  title: string;
  status: "active" | "archived";
  /** True when the session has any unread assistant replies. List-only.
   *  Convenience for `unread_count > 0`. */
  has_unread: boolean;
  /** Number of unread assistant messages (after the read cursor). List-only;
   *  optional so older clients / non-list payloads stay valid. */
  unread_count?: number;
  /** The session's read cursor (second precision): assistant messages created at
   *  or after it are unread. The auto mark-read moves it as soon as the DM is
   *  opened, so a viewer that wants to show where reading stopped captures it
   *  on entry. */
  last_read_at?: string | null;
  /** Latest message in the session, or null when empty. List-only. */
  last_message?: ChatLastMessage | null;
  /** True when the user has pinned this chat to the top of the list.
   *  Optional so older clients / non-list payloads stay valid. */
  pinned?: boolean;
  /** The DM's explicit preset: null = inherit, "base" or a preset name = chosen.
   *  Absent on older servers. */
  preset_name?: string | null;
  /** Per-session runtime override; null = the agent's own runtime. Absent on older servers. */
  runtime_override_id?: string | null;
  /** The runtime sends go to. Absent on older servers. */
  effective_runtime?: ChatEffectiveRuntime | null;
  /** Present for Chats created by an external Channel. Historical Chats keep
   *  their source even after a newer route generation becomes current. */
  channel_source?: ChatChannelSource;
  /** True while a compaction task is active for this DM; sends are refused
   *  (409 chat_compacting) until it ends. Optional for older servers. */
  compacting?: boolean;
  /** Prompt size of the latest completed run and the model's context window,
   *  for the context meter. Absent when that run reported neither. */
  context_tokens?: number | null;
  context_window?: number | null;
  /** Absent for first-party Chats. */
  is_current_channel_route?: boolean;
  /** DM attention projection. List-only; absent on older servers and single-session
   *  payloads. `attention_source` and `attention_since` are null together, and null
   *  exactly when `stale_level` is "none". */
  attention_source?: ChatAttentionSource | null;
  /** ISO time the oldest visible obligation started. */
  attention_since?: string | null;
  stale_level?: ChatStaleLevel;
  /** ISO time the projection next changes (snooze end, 4 h or 24 h crossing, a later due
   *  time). Refetch the list then. Null when nothing is scheduled. */
  next_change_at?: string | null;
  /** Subject keys (`turn:<task_id>`) of visible untyped turns. Listed collapsed with no
   *  colour or age; not part of `stale_level`. */
  attention_unclassified_keys?: string[];
  /** Every displayed subject key. Xong, Để sau and Xong tất cả send these back as the snapshot. */
  attention_keys?: string[];
  /** Displayed asks that still need a reply: the `ask_ids` of the reply-to-ask control. */
  attention_ask_ids?: string[];
  created_at: string;
  updated_at: string;
}

export interface ChatUsageTokens {
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
}

export interface ChatUsageModel {
  tokens: ChatUsageTokens;
  /** Ticks of 1e-10 USD; 0 when the provider priced none of this model's rows. */
  cost_usd_ticks: number;
}

/** `GET /api/chat/sessions/{id}/usage`: totals for this session only. */
export interface ChatSessionUsage {
  session_id: string;
  tokens: ChatUsageTokens;
  /** Tokens from rows the provider did not price; the only ones a client estimates. */
  uncosted_tokens: ChatUsageTokens;
  /** Cost in ticks of 1e-10 USD (1 USD = 1e10 ticks). */
  cost_usd_ticks: number;
  runs: {
    /** Open map: statuses such as `deferred` or `waiting_local_directory` appear as the server adds them. */
    by_status: Record<string, number>;
    /** Finished runs; `metered` reported usage, `unreported` did not (terminal = metered + unreported). */
    terminal: number;
    metered: number;
    unreported: number;
    /** Sum of per-run durations, each clamped at zero. */
    total_run_ms: number;
  };
  /** Open map of visible (`message_kind = 'message'`) chat messages by role. */
  messages: { by_role: Record<string, number> };
  by_model: Record<string, ChatUsageModel>;
  continued_from_session_id: string | null;
  continued_into_session_id: string | null;
  forked_from_session_id: string | null;
}

export interface ChatContinueResponse {
  session: ChatSession;
  previous_session_id: string;
  url: string;
}

export interface ChatForkResponse {
  session: ChatSession;
  previous_session_id: string;
  url: string;
  /** The first message, present when one was sent with the fork. */
  message?: ChatMessage | null;
  /** Draft attachment ids the server bound to the first message. */
  attachment_ids?: string[];
}

export interface PendingChatTaskItem {
  task_id: string;
  status: string;
  chat_session_id: string;
}

export interface PendingChatTasksResponse {
  tasks: PendingChatTaskItem[];
}

/**
 * Boolean fast-path payload for the FAB "running" indicator — returned by
 * GET /api/chat/pending-tasks/has-any. The FAB only needs to know whether any
 * in-flight chat task exists, so it avoids fetching the full task list.
 */
export interface HasPendingChatTasksResponse {
  has_pending: boolean;
}

/**
 * The wakeup that produced a user-role DM message when it fired. Present only
 * on list/page payloads; the realtime `chat:message` event does not carry it.
 * Clients render such a message as a system event row, never a user bubble.
 */
export interface ChatScheduledWakeup {
  id: string;
  agent_id: string;
  /** Human one-liner set with --title; "" when none. */
  title: string;
  /** Verbatim instruction the agent receives (without the model-facing header). */
  instruction: string;
  /** RFC3339 */
  fire_at: string;
  /** RFC3339 */
  created_at: string;
}

export interface ChatMessage {
  id: string;
  chat_session_id: string;
  role: "user" | "assistant";
  content: string;
  task_id: string | null;
  created_at: string;
  /**
   * Set on a reply whose run ran in an earlier DM and was written here by a
   * rollover (CHE-2119). Its tool steps belong to that DM; absent otherwise.
   */
  carried_from_session_id?: string | null;
  /**
   * Attachments linked to this message via the attachment table's
   * chat_message_id FK. Populated by ListChatMessages. UI renders these
   * as file/image cards inside the bubble; the markdown URL inline in
   * `content` may have an expiring signature, while attachment metadata
   * here is stable and the source of truth for click-time download.
   */
  attachments?: import("./attachment").Attachment[];
  /**
   * When set, this is an assistant message synthesized by the server's
   * FailTask fallback (mirrors the issue path's failure system comment).
   * `content` carries the raw daemon-reported errMsg; the front-end maps
   * `failure_reason` (an enum like "agent_error" / "connection_error" /
   * "timeout") to a user-facing label and renders a destructive bubble.
   * Null on success messages and on user messages.
   */
  failure_reason?: string | null;
  /**
   * Wall-clock duration from `task.created_at` (user hit send) to terminal
   * state (completed/failed). Set by the server on assistant messages
   * synthesized by CompleteTask/FailTask. UI renders it as "Replied in
   * 38s" / "Failed after 12s" beneath the bubble. Null on user messages
   * and on legacy assistant messages predating migration 063.
   */
  elapsed_ms?: number | null;
  /**
   * "message" (default) or "no_response" — a completed direct-chat turn that
   * produced no text reply (MUL-4351). Optional/additive: absent on older
   * servers and on user messages; treat a missing value as "message".
   */
  message_kind?: ChatMessageKind;
  /** Up to three server-validated follow-ups generated with this reply. */
  quick_actions?: ChatQuickAction[];
  /** Decision records made from this user bubble; empty on older servers. */
  decision_quotes?: import("./decision").DecisionCard[];
  /** The card a `decision_reference` message announces. */
  decision_ref?: import("./decision").DecisionCard;
  decision_request?: import("./decision").DecisionRequestCard;
  decision_requests?: import("./decision").DecisionRequestCard[];
  /** Set when this message is a fired chat wakeup; absent on older servers. */
  scheduled_wakeup?: ChatScheduledWakeup | null;
  /** Delivery receipt of a user message steered into a running task; absent otherwise. */
  supplement?: ChatSupplement;
  /** Set on a wakeup turn's input (message_kind "wakeup"). */
  wakeup_id?: string | null;
}

export interface ChatMessagesCursor {
  created_at: string;
  id: string;
}

export interface ChatMessagesPage {
  messages: ChatMessage[];
  limit: number;
  has_more: boolean;
  next_cursor?: ChatMessagesCursor | null;
  /** Set on `?around=` windows: messages exist after the window. */
  has_newer?: boolean;
}

/** One DM search hit (`GET /api/chat/search`). `message_id` is null for a title hit. */
export interface ChatSearchHit {
  session_id: string;
  title: string;
  agent_id: string;
  message_id: string | null;
  /** Plain-text window that starts about 40 characters before the first match. */
  snippet: string;
  updated_at: string;
  archived: boolean;
}

export interface ChatSearchPage {
  results: ChatSearchHit[];
  next_cursor: string | null;
}

export interface SendChatMessageResponse {
  /** Accepted into the running reply without creating another turn. */
  steered?: boolean;
  message_created_at?: string;
  /** Input owner of the user message; may differ from the active retry. */
  message_task_id?: string;
  message_id: string;
  task_id: string;
  /** True when the server supports queued follow-up sends. */
  supports_queue?: boolean;
  /**
   * True only when this task was accepted behind another in-flight task in
   * the same chat session. Optional for compatibility with older servers.
   */
  queued?: boolean;
  /**
   * Server-authoritative task creation time. Optimistic StatusPill seed
   * uses this as its anchor so the timer starts from the real `0s` —
   * without it the front-end falls back to its local clock and the
   * timer "snaps backwards" later when WS events update the cache.
   */
  created_at: string;
  /**
   * Attachment ids the server actually bound to this message. The client
   * diffs these against the ids it requested to warn when an attachment
   * silently failed to bind — no extra fetch needed. Optional for forward
   * compat with servers that predate the field.
   */
  attachment_ids?: string[];
}

export interface StartMikaOnboardingResponse {
  /** True only for the request that wrote the opening. */
  started: boolean;
  /**
   * The opening message, already persisted and final. No agent runs to
   * produce it, so there is no task to await — a `started` response means the
   * member's first message from Mika is in the transcript right now.
   */
  message_id?: string;
  created_at?: string;
}

export interface CancelledChatMessage {
  chat_session_id: string;
  message_id: string;
  content: string;
  restore_to_input: boolean;
  /**
   * Attachments detached from the deleted message so a restored draft can
   * re-bind them on re-send. Absent on servers that predate the field.
   */
  attachments?: import("./attachment").Attachment[];
}

export interface CancelTaskResponse extends AgentTask {
  cancelled_chat_message?: CancelledChatMessage;
}

/**
 * One durable draft restore from GET /api/chat/sessions/{id}/draft-restores
 * (#5219): a deferred cancellation settled as empty-transcript after the
 * cancel HTTP response had returned, so the deleted prompt is held
 * server-side until the creator's client applies it to the composer and
 * consumes it (DELETE, idempotent). The chat:cancel_finalized event is only
 * an invalidation hint for this fetch.
 */
export interface ChatDraftRestore {
  /** The deleted user chat message id — stable dedup and consume key. */
  id: string;
  chat_session_id: string;
  task_id?: string;
  content: string;
  /**
   * Attachments detached from the deleted message so a restored draft can
   * re-bind them on re-send.
   */
  attachments?: import("./attachment").Attachment[];
  created_at?: string;
}

export interface ChatDraftRestoresResponse {
  restores: ChatDraftRestore[];
}

/**
 * Response from GET /api/chat/sessions/{id}/pending-task.
 * All fields are absent when the session has no in-flight task.
 *
 * `created_at` is the server-authoritative anchor for the chat StatusPill's
 * elapsed-seconds timer — the optimistic seed in chat-window.tsx fills in
 * task_id/status only, then this query catches up with the real created_at
 * so the timer survives refresh / reopen without "resetting to 0s".
 */
export interface ChatQueuedTask {
  task_id: string;
  status: string;
  created_at: string;
  message_id?: string;
  content?: string;
  /** Set when a chat wakeup started this turn; `content` is then empty. */
  wakeup_id?: string;
}

/**
 * Delivery state of a DM follow-up steered into the running task (CHE-2820).
 * `pending`/`delivering`: added to the run; `delivered`: the agent read it;
 * `uncertain`: claimed but never confirmed (it may have arrived); `failed`:
 * never claimed before the turn ended, so it is safe to send as a new run.
 */
export type ChatSupplementStatus =
  | "pending"
  | "delivering"
  | "delivered"
  | "uncertain"
  | "failed";

export interface ChatSupplement {
  message_id: string;
  chat_session_id: string;
  task_id: string;
  status: ChatSupplementStatus;
  failure_reason: string | null;
  delivered_at: string | null;
  /** Set when the read confirmation landed after a resend: the agent may see the message twice. */
  acked_after_resend_at: string | null;
  /** Set once the message was resent as a new queued run. */
  resent_task_id: string | null;
}

export interface ResendChatSupplementResponse {
  task_id: string;
  supplement: ChatSupplement;
}

/** Whether the head task of a DM can take a steered follow-up now. */
export type ChatHeadSupplement = "capable" | "starting" | "unsupported";

export interface PrioritizeQueuedChatTaskResponse {
  task_id: string;
  /** Server-authoritative task to stop after the selected task is prioritized. */
  active_task_id?: string;
}

export interface ChatPendingTask {
  task_id?: string;
  status?: string;
  created_at?: string;
  /**
   * Why a `waiting_local_directory` task is parked: the directory it needs and,
   * when known, the short id of the task holding it. Set only while that status
   * is current — see promotePendingChatTask, which clears it on every other
   * transition so a stale hold can never be read as a live one. Absent on
   * servers predating the field, which renders as the bare waiting label.
   */
  wait_reason?: string;
  /** Explicit capability gate; absent on servers predating follow-up queues. */
  supports_queue?: boolean;
  /** This caller can add text to the exact running turn; absent on older servers. */
  can_supplement?: boolean;
  /**
   * Whether a queued follow-up can be steered into the head task. `starting`
   * means the run has not negotiated yet: wait, do not read it as unsupported.
   * Absent on servers predating steering, which render as unsupported.
   */
  head_supplement?: ChatHeadSupplement;
  /**
   * Ordered follow-ups behind the root task. The root may itself still have
   * database status `queued` before claim, but is never duplicated here.
   */
  queued_tasks?: ChatQueuedTask[];
}

export type ChatWakeupKind = "condition" | "at" | "check";

/**
 * A member's change to an active wakeup's timing (PATCH …/wakeups/{id}). A
 * reminder takes `at`; a check `interval_seconds` and/or `expires_at`; a
 * condition `expires_at`. What is left out keeps its current value.
 */
export interface ChatWakeupTiming {
  at?: string;
  interval_seconds?: number;
  expires_at?: string;
}

export type ChatWakeupStatus =
  | "active"
  | "fired"
  | "expired"
  | "cancelled"
  | "failed";

/**
 * A promise an agent made in a chat to come back and report: when a condition
 * holds ("condition"), at a time ("at"), or on periodic checks ("check"). Every
 * wakeup ends; `expires_at` is its deadline, and the agent comes back once more
 * when the deadline passes first.
 */
export interface ChatWakeup {
  id: string;
  chat_session_id: string;
  /** Only on the cross-conversation list. */
  chat_session_title?: string;
  agent_id: string;
  title: string;
  instruction: string;
  kind: ChatWakeupKind;
  condition?: Record<string, unknown> | null;
  interval_seconds: number | null;
  fire_at: string | null;
  next_eval_at: string;
  expires_at: string;
  status: ChatWakeupStatus;
  end_reason: string | null;
  ended_at: string | null;
  check_count: number;
  last_check_note: string | null;
  last_checked_at: string | null;
  last_task_id: string | null;
  last_task_status?: string;
  last_fired_at: string | null;
  last_error: string | null;
  source_message_id: string | null;
  /** The turn that created it; its reply shows the wakeup card. */
  source_task_id: string | null;
  created_at: string;
  updated_at: string;
  /** Fork issue watch: set when this wakeup watches an issue rather than the clock; absent on a time wakeup. */
  issue_id?: string;
  event?: string;
  until_status?: string;
  on_timeout?: string;
}
