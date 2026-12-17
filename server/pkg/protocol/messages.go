package protocol

import (
	"encoding/json"
	"time"
)

const (
	DaemonCapabilitySkillBundlesV1      = "skill-bundles-v1"
	DaemonCapabilityCoalescedCommentsV1 = "coalesced-comments-v1"
	// DaemonCapabilityStepCoalescedCommentsV1 advertises that the daemon renders
	// coalesced comments and per-thread reply instructions inside step/assignment
	// prompts (CHE-11109). Older daemons omit it so the server leaves step-run
	// coalesced comments out of delivered_comment_ids for completion reconcile.
	DaemonCapabilityStepCoalescedCommentsV1 = "step-coalesced-comments-v1"
	// DaemonCapabilityLocalWorktreeV1 advertises that the daemon implements
	// worktree mode for local_directory resources (execution_mode=worktree).
	//
	// This is a CAPABILITY rather than a version check on purpose. The failure
	// mode of getting it wrong is not a missing field — a daemon without the
	// implementation json-skips execution_mode and runs the task IN PLACE,
	// editing the working copy the user asked to isolate. Version strings
	// cannot answer that reliably: a git-describe dev build ("v0.4.21-24-g…")
	// is deliberately exempted from the version floor so `make daemon` stays
	// unblocked, which let exactly such a daemon through (MUL-5707). A daemon
	// that implements the mode says so; one that does not, cannot.
	DaemonCapabilityLocalWorktreeV1 = "local-worktree-v1"
	// DaemonCapabilitySourceContextQuickCreateV1 advertises support for the
	// two-section quick-create prompt that keeps a new instruction separate
	// from immutable historical source context.
	DaemonCapabilitySourceContextQuickCreateV1 = "source_context_quick_create_v1"

	// DaemonCapabilityBackgroundOutputOnlyV1 advertises that the daemon can run an
	// output_only background task (CHE-4100): a prompt built from the task's
	// bounded context input, returning text in the task output. The server hands
	// such a task only to a runtime that lists this; a daemon without it never
	// sees one (chat_compaction tasks are unaffected).
	DaemonCapabilityBackgroundOutputOnlyV1 = "background_output_only_v1"

	// DaemonCapabilityRPCV1 advertises that the daemon can carry
	// request/response RPCs over the WebSocket control connection (MUL-4257).
	// Gated so only daemons+servers that both support it route claim over WS;
	// everyone else keeps using the HTTP claim endpoint.
	DaemonCapabilityRPCV1 = "rpc-v1"
	// DaemonCapabilityTaskTerminalHintV1 is a server capability, sent in the
	// WebSocket heartbeat ack: the server pushes EventDaemonTaskTerminal when it
	// moves a task to a terminal state. Only then may a daemon on that
	// connection poll task status at its long safety-net interval; against an
	// older server it keeps the short cancellation poll.
	DaemonCapabilityTaskTerminalHintV1 = "task-terminal-hint-v1"
	// DaemonCapabilityClaimPollHintsV1 advertises that the daemon understands
	// the batch-claim response's safety-poll metadata. The server only performs
	// the extra deferred-task lookup for clients that opt in, and an older
	// server's missing fields make a newer daemon retain its short fallback.
	DaemonCapabilityClaimPollHintsV1 = "claim-poll-hints-v1"
	// DaemonCapabilityForceRecheckV1 requests presence-aware batch claim
	// acknowledgements on both HTTP and WebSocket.
	DaemonCapabilityForceRecheckV1 = "force-recheck-v1"

	// DaemonCapabilityPlatformSkillV1 advertises that the daemon's runtime
	// brief names the merged `multica-platform` skill instead of the
	// per-domain built-ins it replaced (MUL-6986).
	//
	// The brief is assembled by the daemon, so a backend upgrade does not
	// rewrite it: a daemon released before that merge still tells the agent to
	// "read the `multica-working-on-issues` skill", a name this server no
	// longer ships. Without this gate the pointer dangles and the agent is left
	// hunting for a skill that is not installed. When it is absent the server
	// ships a redirect stub under the old name; when it is present it ships
	// nothing extra, so the stub retires itself as daemons update.
	DaemonCapabilityPlatformSkillV1 = "platform-skill-v1"

	// DaemonCapabilityCheckoutKeepsWorkV1 advertises that the daemon's
	// `multica repo checkout` keeps an existing checkout that holds work
	// (uncommitted changes, untracked files, unpushed commits) instead of
	// resetting it (MUL-7284).
	//
	// The server hands an automatic retry that must start a fresh session its
	// parent's workdir only when this is present (MUL-7034). That session has no
	// memory of the work in the directory and will fetch its repositories again.
	// An older daemon's checkout resets an existing checkout and deletes that
	// work, so such a daemon keeps getting a fresh directory and the parent's
	// stays untouched on disk.
	DaemonCapabilityCheckoutKeepsWorkV1 = "checkout-keeps-work-v1"
	// DaemonCapabilityJoinedWakeupsV1 advertises that the daemon renders the
	// claim's wakeup_joined field into the prompt. Only such a claim takes
	// along the inputs of wakeup rules that waited for this run; for any other
	// daemon those rules keep their inputs and start a run of their own.
	DaemonCapabilityJoinedWakeupsV1 = "joined-wakeups-v1"
	// DaemonCapabilityTaskSupplementV1 advertises that this provider run can accept
	// an additional text instruction without cancelling or starting a task.
	// It is persisted when this exact task enters running; absence always means
	// unsupported so mixed server/daemon versions fail closed.
	DaemonCapabilityTaskSupplementV1 = "task-supplement-v1"
	// DaemonCapabilityTaskSupplementPREventV1 advertises that this provider run
	// can accept a typed, system-labelled PR event notice. It is negotiated and
	// stored apart from task-supplement-v1, so member steering and PR events
	// coexist on one task and a daemon with only the old capability never
	// receives a PR event through the mid-run channel.
	DaemonCapabilityTaskSupplementPREventV1 = "task-supplement-pr-event-v1"
	// DaemonCapabilityTaskSupplementPREventV2 is v1 plus wakeup items: a
	// condition wakeup's instruction delivered to a live run through the same
	// typed delivery table (CHE-6971, scope amendment SA-1). The server records
	// it only when the daemon offers it; PR items behave exactly as under v1.
	DaemonCapabilityTaskSupplementPREventV2 = "task-supplement-pr-event-v2"
	// DaemonCapabilityTaskSupplementChatV1 extends task-supplement-v1 to a DM
	// chat run: a steered follow-up is claimed through the same supplement
	// endpoints. Offered only for chat tasks, so an old daemon's chat run has
	// no capability row and its follow-ups stay queued.
	DaemonCapabilityTaskSupplementChatV1 = "task-supplement-chat-v1"
	// DaemonCapabilityPiProcessCleanupV1 promises that this Pi/omp run joins
	// descendant cleanup and explicitly confirms its cancellation outcome.
	// Persist only at start; old daemons must retain their cancellation contract.
	DaemonCapabilityPiProcessCleanupV1 = "pi-process-cleanup-v1"
	// Muse workers run outside the daemon process tree and must acknowledge
	// execution shutdown before cancellation can release subsequent work.
	DaemonCapabilityMuseAppProcessCleanupV1 = "museapp-process-cleanup-v1"
	// DaemonCapabilityWorkflowStatusRulesV1 advertises that the daemon's
	// runtime brief drops its built-in in_progress / in_review rules for an
	// issue whose claim carries a project workflow (MUL-8145). Only then may
	// the server leave out the workflow brief's lines that override those
	// rules; an older daemon still states them, so it keeps getting them.
	DaemonCapabilityWorkflowStatusRulesV1 = "workflow-status-rules-v1"
	// DaemonCapabilityWorkflowStatusMapV1 advertises that the daemon's
	// runtime brief states the status-map rules for an issue whose claim
	// carries a status-map workflow brief (MUL-9913). Without it the server
	// keeps sending the per-step command brief those daemons point at.
	DaemonCapabilityWorkflowStatusMapV1 = "workflow-status-map-v1"
	// DaemonCapabilityTaskSupplementAuthorV1 is sent when claiming a
	// supplement: the daemon renders the claim's author_type, so an agent's
	// message is presented as an agent's. Without it the server marks an
	// agent's message in its content instead.
	DaemonCapabilityTaskSupplementAuthorV1 = "task-supplement-author-v1"
	// DaemonCapabilityCLICommentSteerV1 advertises that the multica CLI this
	// daemon puts on the agent's PATH has `issue comment add --steer`. The
	// server tells a squad leader about steering only then.
	DaemonCapabilityCLICommentSteerV1 = "cli-comment-steer-v1"
	// DaemonCapabilityAppliedSettingsV1 advertises that the daemon reports the
	// launch selection it passed to the CLI (model, thinking level, service
	// tier, context args) for each claim, via /api/daemon/tasks/{id}/applied-settings.
	DaemonCapabilityAppliedSettingsV1 = "applied-settings-v1"
	// DaemonCapabilityRuntimeProfileV1 advertises that the daemon honors the
	// claim's harness_profile (personal | managed). A daemon without it would
	// drop the field and launch the user's personal config, so the server never
	// hands a managed task to a claimer that lacks it.
	DaemonCapabilityRuntimeProfileV1 = "runtime-profile-v1"
	// DaemonCapabilityDocCommentV1 advertises that the daemon runs doc
	// discussion tasks (MUL-9933): it renders their prompt and brief, and its
	// CLI has `doc comment add`. An older daemon would treat such a task as an
	// issue run with no issue, so the claim fails it before launch instead.
	DaemonCapabilityDocCommentV1 = "doc-comment-v1"
	// DaemonCapabilityLarkCLIAutoInstallV1 advertises that the daemon handles
	// PendingWorkKindLarkCLIEnsure notifications and reports companion lark-cli
	// installation progress via POST /api/daemon/runtimes/{id}/cli-tools.
	DaemonCapabilityLarkCLIAutoInstallV1 = "lark-cli-auto-install-v1"

	TaskSupplementFailureTurnNotStarted   = "turn_not_started"
	TaskSupplementFailureProviderRejected = "provider_rejected"
	TaskSupplementFailureTimeout          = "timeout"
	TaskSupplementFailureTurnEnded        = "turn_ended"

	// AppCapabilityChatDraftRestoreV1 is advertised (X-Client-Capabilities) by
	// app clients that understand the durable draft-restore recovery path:
	// chat:cancel_finalized as an invalidation hint plus the draft-restores
	// endpoint. Cancelling a started-but-empty chat task defers the
	// empty/non-empty judgment (#5219), so its cancel response carries no
	// synchronous restore — a client without this capability would silently
	// drop the user's prompt, and keeps the legacy synchronous restore instead.
	AppCapabilityChatDraftRestoreV1 = "chat-draft-restore-v1"

	// AppCapabilityWorkspaceGuestsV1 is advertised (X-Client-Capabilities) by
	// clients that can render the guest member role. Workspace member and
	// invitation lists leave guest rows out for any other caller: clients
	// released before guests index their role tables by role and crash on an
	// unknown one. Authorization never depends on it.
	AppCapabilityWorkspaceGuestsV1 = "workspace-guests-v1"
)

// ChatQuickAction is a server-validated follow-up attached to one assistant
// reply. Label is the concise chip text; Prompt is the full next user turn.
type ChatQuickAction struct {
	Label   string `json:"label"`
	Prompt  string `json:"prompt"`
	Primary bool   `json:"primary,omitempty"`
}

// RPCRequestPayload is the generic daemon→server request envelope carried in a
// protocol.Message of type EventDaemonRPCRequest. RequestID correlates the
// response; Method selects the server-side handler (e.g. "tasks.claim"); Body
// is the method-specific request JSON.
type RPCRequestPayload struct {
	RequestID string          `json:"request_id"`
	Method    string          `json:"method"`
	Body      json.RawMessage `json:"body,omitempty"`
	// TimeoutMs is the server-side execution budget in milliseconds. The server
	// bounds the handler's context by it so a slow RPC is cancelled (its work
	// rolled back) rather than committing after the daemon has already timed
	// out waiting and fallen back to HTTP (MUL-4257). 0 means no server-side
	// bound (connection-lifetime only).
	TimeoutMs int64 `json:"timeout_ms,omitempty"`
}

// RPCResponsePayload is the server→daemon reply, carried in a
// protocol.Message of type EventDaemonRPCResponse. RequestID echoes the
// request. Status mirrors an HTTP status so the daemon can treat WS and HTTP
// outcomes uniformly. Exactly one of Body / Error is meaningful: Body on
// success (2xx), Error on failure.
type RPCResponsePayload struct {
	RequestID string          `json:"request_id"`
	Status    int             `json:"status"`
	Body      json.RawMessage `json:"body,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// Message is the envelope for all WebSocket messages.
type Message struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// TaskDispatchPayload is sent from server to daemon when a task is assigned.
type TaskDispatchPayload struct {
	TaskID      string `json:"task_id"`
	IssueID     string `json:"issue_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// TaskAvailablePayload carries content-free task and supplement wakeup hints.
// Supplement hints require an exact task ID; the daemon claims durable input
// through the corresponding HTTP endpoint.
type TaskAvailablePayload struct {
	RuntimeID string `json:"runtime_id"`
	TaskID    string `json:"task_id,omitempty"`
}

// RuntimeProfilesChangedPayload is sent from server to daemon as a wakeup hint
// when a workspace custom runtime profile is created, edited, disabled, or
// deleted. The daemon still fetches profiles and registers runtimes through the
// existing HTTP endpoints.
type RuntimeProfilesChangedPayload struct {
	WorkspaceID      string `json:"workspace_id"`
	RuntimeProfileID string `json:"runtime_profile_id,omitempty"`
}

// WorkspacesChangedPayload is an account-scoped hint that asks a daemon to
// reconcile its workspace membership set. The server remains authoritative;
// no workspace data is embedded in the event.
type WorkspacesChangedPayload struct{}

// PendingWorkKind values carried by PendingWorkPayload.Kind. The kind is
// advisory only — the daemon reacts identically to every kind (one immediate
// heartbeat, which claims whatever is queued) — so an unknown value from a
// newer server stays safe on an older daemon.
const (
	PendingWorkKindModelList        = "model_list"
	PendingWorkKindLocalSkills      = "local_skills"
	PendingWorkKindLocalSkillImport = "local_skill_import"
	// PendingWorkKindEnvironmentCommand asks a daemon that supports it to claim
	// its queued environment commands instead of heartbeating. Older daemons
	// heartbeat as for any kind, which claims nothing.
	PendingWorkKindEnvironmentCommand = "environment_command"
)

// PendingWorkPayload is sent from server to daemon as a wakeup hint when a
// heartbeat-carried request is enqueued for a runtime. The daemon responds by
// sending one immediate heartbeat for RuntimeID instead of waiting for its next
// scheduled tick; the request itself is still claimed through the normal
// heartbeat path, so this event carries no work and is safe to lose, duplicate,
// or ignore (MUL-5444).
type PendingWorkPayload struct {
	RuntimeID string `json:"runtime_id"`
	Kind      string `json:"kind,omitempty"`
}

// TaskProgressPayload is sent from daemon to server during task execution.
type TaskProgressPayload struct {
	TaskID  string `json:"task_id"`
	Summary string `json:"summary"`
	Step    int    `json:"step,omitempty"`
	Total   int    `json:"total,omitempty"`
}

// TaskUsageUpdatedPayload invalidates cached usage after a successful report.
// It carries no usage values; clients refetch through their authorized APIs.
// The run's scope, like every other task event's, lets a client refresh only
// the issue, chat or doc the run belongs to.
type TaskUsageUpdatedPayload struct {
	TaskID        string `json:"task_id"`
	IssueID       string `json:"issue_id,omitempty"`
	ChatSessionID string `json:"chat_session_id,omitempty"`
	DocID         string `json:"doc_id,omitempty"`
}

// TaskFailRequest reports the terminal failure of a daemon task.
type TaskFailRequest struct {
	Error          string `json:"error"`
	SessionID      string `json:"session_id,omitempty"`
	WorkDir        string `json:"work_dir,omitempty"`
	DurableWorkDir string `json:"durable_work_dir,omitempty"`
	FailureReason  string `json:"failure_reason,omitempty"`
	// A worktree can produce a branch even when its task fails.
	BranchName string `json:"branch_name,omitempty"`
	// A missing rollout invalidates the withheld session's resume pointer.
	SessionRolloutMissing bool `json:"session_rollout_missing,omitempty"`
	// A known unresumable session must also be retired for subsequent tasks.
	RetiredSessionID string `json:"retired_session_id,omitempty"`
	// Older daemons and incomplete transcripts leave this proof unset.
	NoToolCallsStarted bool `json:"no_tool_calls_started,omitempty"`
	// TimeoutCheckpoint (CHE-9761): the daemon's facts about a run that hit its
	// time cap. Raw on purpose: a malformed field is dropped by the service
	// validator, never turned into a 400 for the fail report itself. Older
	// daemons omit it.
	TimeoutCheckpoint json.RawMessage `json:"timeout_checkpoint,omitempty"`
}

// TaskCompletedPayload is sent from daemon to server when a task finishes.
type TaskCompletedPayload struct {
	TaskID string `json:"task_id"`
	PRURL  string `json:"pr_url,omitempty"`
	Output string `json:"output,omitempty"`
}

// ChatQuickActionsPayload supplements one completed chat turn with the
// sanitized follow-up actions from the daemon's suggestion pass. An empty
// QuickActions list is a meaningful terminal state — it resolves the
// pending skeleton with "no suggestions this turn".
type ChatQuickActionsPayload struct {
	ChatSessionID string            `json:"chat_session_id"`
	TaskID        string            `json:"task_id"`
	MessageID     string            `json:"message_id"`
	QuickActions  []ChatQuickAction `json:"quick_actions"`
	// Failed marks a supplement that resolves the client's refresh spinner
	// because the regeneration FAILED (the provider pass or its delivery), not
	// because it produced new suggestions. QuickActions then carries the turn's
	// unchanged pills; the client shows a "couldn't refresh" notice instead of
	// treating unchanged content as a silent success (MUL-5149). Omitted (false)
	// on the normal success path and for the automatic best-effort pass.
	Failed bool `json:"failed,omitempty"`
}

// TaskMessagePayload represents a single agent execution message (tool call, text, etc.)
type TaskMessagePayload struct {
	// CallID is an opaque tool-call identity scoped to one backend execution.
	CallID  string         `json:"call_id,omitempty"`
	TaskID  string         `json:"task_id"`
	IssueID string         `json:"issue_id,omitempty"`
	Seq     int            `json:"seq"`
	Type    string         `json:"type"`              // "text", "tool_use", "tool_result", "error"
	Tool    string         `json:"tool,omitempty"`    // tool name for tool_use/tool_result
	Content string         `json:"content,omitempty"` // text content
	Input   map[string]any `json:"input,omitempty"`   // tool input (tool_use only)
	Output  string         `json:"output,omitempty"`  // tool output (tool_result only)
	// OutputTruncated reports whether Output is the whole tool output that ran
	// (tool_result only). Tri-state: omitted means no daemon ever measured this
	// record — historical rows and older installed daemons — which clients must
	// present as unknown rather than as complete.
	OutputTruncated *bool  `json:"output_truncated,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
	// DetailsHidden reports that the agent restricts its tool inputs and
	// outputs and this reader is not allowed them: Input, Output and Content
	// were removed from this tool_use/tool_result, not empty to begin with.
	DetailsHidden bool `json:"details_hidden,omitempty"`
}

// WithoutToolDetails returns the message as a reader outside an agent's tool
// details audience gets it. A tool call keeps its name, identity and timing;
// its input, output and any text it carried are dropped. Prose, reasoning and
// errors are not tool details and pass through unchanged.
func (p TaskMessagePayload) WithoutToolDetails() TaskMessagePayload {
	if p.Type != "tool_use" && p.Type != "tool_result" {
		return p
	}
	p.Input = nil
	p.Output = ""
	p.Content = ""
	p.OutputTruncated = nil
	p.DetailsHidden = true
	return p
}

// DaemonRegisterPayload is sent from daemon to server on connection.
type DaemonRegisterPayload struct {
	DaemonID      string              `json:"daemon_id"`
	AgentID       string              `json:"agent_id"`
	Runtimes      []RuntimeInfo       `json:"runtimes"`
	DaemonSandbox *DaemonSandboxState `json:"daemon_sandbox,omitempty"`
}

// DaemonSandboxState is the startup snapshot a daemon reports during runtime
// registration. It is replaced with the rest of registration metadata.
type DaemonSandboxState struct {
	Mode             string   `json:"mode"`
	Isolated         bool     `json:"isolated"`
	Broker           string   `json:"broker"`
	UnsandboxedPaths []string `json:"unsandboxed_paths"`
}

// RuntimeInfo describes an available agent runtime on the daemon's machine.
type RuntimeInfo struct {
	Type          string              `json:"type"`
	Version       string              `json:"version"`
	Status        string              `json:"status"`
	DaemonSandbox *DaemonSandboxState `json:"daemon_sandbox,omitempty"`
}

// ChatMessagePayload is broadcast when a new chat message is created.
type ChatMessagePayload struct {
	ChatSessionID string `json:"chat_session_id"`
	MessageID     string `json:"message_id"`
	Role          string `json:"role"`
	Content       string `json:"content"`
	TaskID        string `json:"task_id,omitempty"`
	CreatedAt     string `json:"created_at"`
	MessageKind   string `json:"message_kind,omitempty"`
}

// ProgressCardPayload is the typed content of a progress card
// (dm_progress_delivery.payload). It holds IDs, statuses and change kinds only:
// titles are resolved at read time under the access gate (CHE-3369 I6).
type ProgressCardPayload struct {
	Items []ProgressCardItem `json:"items"`
	// Epics lists the epics whose completion episode fired with this card
	// (CHE-3473 M13): once per episode, never again until a reopen starts the next.
	Epics []ProgressCardEpic `json:"epics,omitempty"`
}

// ProgressCardEpic announces one fired completion episode of a reporting root.
// Cancelled counts tracked descendants that ended cancelled, reported apart.
type ProgressCardEpic struct {
	IssueID   string `json:"issue_id"`
	Revision  int32  `json:"revision"`
	Cancelled int64  `json:"cancelled,omitempty"`
}

// ProgressCardItem is one issue's net change since the last card: FromStatus is
// the status the DM was last told, Status the current one.
type ProgressCardItem struct {
	IssueID    string   `json:"issue_id"`
	Status     string   `json:"status"`
	FromStatus string   `json:"from_status"`
	Kinds      []string `json:"kinds"`
	// DuplicateOf names the original of an issue cancelled as a duplicate, only
	// while the card's owner can read it. FollowOffer is true when the lane does
	// not follow that original yet: the card offers a one-click follow, and the
	// follow endpoint repeats the access check (CHE-3473 M10, D6).
	DuplicateOf string `json:"duplicate_of,omitempty"`
	FollowOffer bool   `json:"follow_offer,omitempty"`
}

// Chat message kinds (chat_message.message_kind). Additive: unknown values
// degrade to ChatMessageKindMessage on older readers.
const (
	// ChatMessageKindMessage is an ordinary user/assistant message.
	ChatMessageKindMessage             = "message"
	ChatMessageKindContinuationSummary = "continuation_summary"
	// ChatMessageKindCompactionSummary is the agent-written summary that opens a
	// new compaction epoch inside the same DM.
	ChatMessageKindCompactionSummary = "compaction_summary"
	// ChatMessageKindCompactNotice is the server-authored note that a DM was (or
	// failed to be) automatically compacted. It is an assistant row that never
	// enters a prompt.
	ChatMessageKindCompactNotice = "compact_notice"
	// ChatMessageKindModelChangeNotice is the server-authored note that the
	// runtime changed, or tried to change, the model serving a turn
	// (CHE-10140). Like a compact notice it is an assistant row that never
	// enters a prompt.
	ChatMessageKindModelChangeNotice = "model_change_notice"
	// ChatMessageKindNoResponse marks a direct-chat turn the agent completed
	// without any text reply — a visible, deliberate terminal outcome rather
	// than a silently-dropped turn (MUL-4351).
	ChatMessageKindNoResponse = "no_response"
	// ChatMessageKindProgressCard is the server-authored DM progress card
	// (CHE-3369). Its content is a titleless fallback line; the typed payload
	// lives in dm_progress_delivery.
	ChatMessageKindProgressCard = "progress_card"
	// ChatMessageKindOnboardingKickoff is the server-authored, hidden first
	// turn used to start Mika's onboarding conversation. It is persisted so
	// the runtime receives a normal immutable chat input batch. User-facing
	// APIs filter it out; clients also ignore the kind defensively.
	ChatMessageKindOnboardingKickoff = "onboarding_kickoff"
	// ChatMessageKindDecisionReference is the server-authored note that a
	// decision was recorded from this DM. Its decision_answer_id names the card.
	ChatMessageKindDecisionReference    = "decision_reference"
	ChatMessageKindDecisionRequest      = "decision_request"
	ChatMessageKindDecisionCancelNotice = "decision_cancel_notice"
	// ChatMessageKindAskRecovery is the automatic notice that an ask never
	// reached this person. It is not a decision request and carries no action.
	ChatMessageKindAskRecovery = "ask_recovery"
	// ChatMessageKindStepWatchdog is the automatic notice that the step watchdog
	// acted on an issue the person requested (CHE-6116). Like ask recovery, it
	// carries no action.
	ChatMessageKindStepWatchdog = "step_watchdog"
	// ChatMessageKindOnboardingOpening marks the assistant reply produced by
	// the onboarding kickoff. The kickoff row itself never reaches clients, so
	// the opening self-describes: chat renders the starter cards under this
	// kind instead of quick-action chips (MUL-5765).
	ChatMessageKindOnboardingOpening = "onboarding_opening"
	// ChatMessageKindWakeup is the server-authored input of a turn a chat
	// wakeup started. Its content is for the runtime; clients render a
	// divider naming the wakeup (wakeup_id) instead of the text.
	ChatMessageKindWakeup = "wakeup"
)

// ChatDonePayload is broadcast when an agent finishes responding to a chat
// message. Carries the freshly-persisted assistant ChatMessage so the client
// can write it into the messages cache inline — avoids a refetch round-trip
// during the live-timeline → AssistantMessage handoff that previously caused
// a visible flicker (#2123).
//
// MessageKind is additive (MUL-4351): older clients ignore it and fall back to
// the non-empty Content the server always sends, so a no_response turn still
// renders a real bubble instead of an empty one. Because direct-chat completion
// now always writes exactly one assistant row (message or no_response),
// MessageID/Content/CreatedAt/ElapsedMs are always populated for direct chat —
// the omitempty tags only elide fields for the legacy paths that broadcast
// without a row.
type ChatDonePayload struct {
	ChatSessionID string            `json:"chat_session_id"`
	TaskID        string            `json:"task_id"`
	MessageID     string            `json:"message_id,omitempty"`
	Content       string            `json:"content,omitempty"`
	ElapsedMs     int64             `json:"elapsed_ms,omitempty"`
	CreatedAt     string            `json:"created_at,omitempty"`
	MessageKind   string            `json:"message_kind,omitempty"`
	QuickActions  []ChatQuickAction `json:"quick_actions,omitempty"`
	// QuickActionsPending tells clients a chat:quick_actions supplement will
	// follow for this turn (render a placeholder). Never true when
	// QuickActions is already populated.
	QuickActionsPending bool `json:"quick_actions_pending,omitempty"`
	// Present only for a completed direct-chat reply eligible for an OS alert.
	// Older clients ignore it; older servers omit it without affecting chat.
	Notification *ChatReplyNotification `json:"notification,omitempty"`
}

type ChatReplyNotification struct {
	WorkspaceID string `json:"workspace_id"`
	Title       string `json:"title"`
}

type ChatReplyNotificationPayload struct {
	WorkspaceID   string `json:"workspace_id"`
	ChatSessionID string `json:"chat_session_id"`
	MessageID     string `json:"message_id"`
	Title         string `json:"title"`
	Body          string `json:"body"`
}

// Outcome values carried by ChatCancelFinalizedPayload.
const (
	// ChatCancelOutcomeStopped: the transcript turned out non-empty, so a
	// "Stopped." assistant message was persisted.
	ChatCancelOutcomeStopped = "stopped"
	// ChatCancelOutcomeRestored: the transcript stayed empty, so the
	// triggering user message was deleted and its content should be
	// restored into the composer as a draft.
	ChatCancelOutcomeRestored = "restored"
)

// ChatCancelFinalizedPayload is broadcast when a cancelled chat task's
// deferred finalization settles (#5219). The cancel HTTP response cannot
// carry this outcome — it is only known after the daemon's transcript flush —
// so clients react to this event instead: outcome "stopped" inserts the
// assistant message (MessageID/Content/... describe the new row, shaped like
// ChatDonePayload), outcome "restored" removes the deleted user message from
// caches and prompts the initiator's client to fetch the durable draft
// restore from the creator-authorized endpoint. The restored prompt's content
// and attachments deliberately never ride this workspace-wide broadcast.
type ChatCancelFinalizedPayload struct {
	Outcome       string `json:"outcome"`
	ChatSessionID string `json:"chat_session_id"`
	TaskID        string `json:"task_id"`
	// InitiatorUserID is the human who triggered the cancelled task. Only
	// this user's client needs to fetch the draft restore (the endpoint is
	// creator-authorized regardless); clients treat a missing value as
	// "not me".
	InitiatorUserID string `json:"initiator_user_id,omitempty"`
	MessageID       string `json:"message_id,omitempty"`
	// Content/MessageKind/CreatedAt/ElapsedMs describe the persisted
	// "Stopped." assistant row and are set only for outcome "stopped" —
	// the same exposure surface as chat:done.
	Content     string `json:"content,omitempty"`
	MessageKind string `json:"message_kind,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	ElapsedMs   int64  `json:"elapsed_ms,omitempty"`
}

// ChatSessionReadPayload is broadcast when the creator marks a session as read.
// Fires to other devices so their unread counts stay in sync.
type ChatSessionReadPayload struct {
	ChatSessionID string `json:"chat_session_id"`
}

type ChatSessionCreatedPayload struct {
	WorkspaceID           string                   `json:"workspace_id"`
	ChatSessionID         string                   `json:"chat_session_id"`
	AgentID               string                   `json:"agent_id"`
	CreatorID             string                   `json:"creator_id"`
	Title                 string                   `json:"title"`
	ChannelSource         ChatSessionChannelSource `json:"channel_source"`
	IsCurrentChannelRoute bool                     `json:"is_current_channel_route"`
}

type ChatSessionChannelSource struct {
	ChannelType    string `json:"channel_type"`
	InstallationID string `json:"installation_id"`
	RouteRevision  int64  `json:"route_revision"`
}

// ChatSessionDeletedPayload is broadcast when a chat session is hard-deleted
// so other tabs/devices drop it from their session lists and reset the active
// pointer if it referenced the deleted session.
type ChatSessionDeletedPayload struct {
	ChatSessionID string `json:"chat_session_id"`
}

// ChatSessionUpdatedPayload is broadcast when a user-editable field on a
// chat session changes (today: title via inline rename). Other tabs/devices
// patch the session row in their cached list so the dropdown stays in sync
// without a full refetch.
// ChatWakeupChangedPayload says one chat wakeup was created, changed, fired or
// ended. Receivers refetch the session's wakeups; TaskID is set when the
// change started a turn, so they can also pick up its hidden input row.
type ChatWakeupChangedPayload struct {
	ChatSessionID string `json:"chat_session_id"`
	WakeupID      string `json:"wakeup_id"`
	Status        string `json:"status"`
	TaskID        string `json:"task_id,omitempty"`
}

type ChatSessionUpdatedPayload struct {
	ChatSessionID          string `json:"chat_session_id"`
	Title                  string `json:"title"`
	ContinuedIntoSessionID string `json:"continued_into_session_id,omitempty"`
	// ProjectID is set only by the project-context update path. The double
	// pointer distinguishes an omitted field from an explicit JSON null.
	ProjectID **string `json:"project_id,omitempty"`
	// Pinned is set only by the pin/unpin path; nil on a plain rename so a
	// receiver leaves the existing pin state untouched.
	Pinned *bool `json:"pinned,omitempty"`
	// Status is set only by the archive/unarchive path ("active"/"archived");
	// nil on rename/pin so a receiver leaves the existing status untouched.
	Status *string `json:"status,omitempty"`
	// Compacting is set only when a compaction task starts or ends; nil leaves
	// the receiver's value untouched.
	Compacting *bool `json:"compacting,omitempty"`
	// CompactAgentName is the agent running the compaction (set with
	// Compacting=true). CompactFallbackReason is why the configured compaction
	// agent was skipped and the DM agent runs it instead; empty otherwise.
	CompactAgentName      string `json:"compact_agent_name,omitempty"`
	CompactFallbackReason string `json:"compact_fallback_reason,omitempty"`
	UpdatedAt             string `json:"updated_at,omitempty"`
}

// DaemonHeartbeatRequestPayload is sent from daemon to server over WebSocket
// to update last_seen_at and pull pending actions for a single runtime.
// Mirrors the body of POST /api/daemon/heartbeat so both transports share
// identical semantics.
type DaemonHeartbeatRequestPayload struct {
	RuntimeID string `json:"runtime_id"`
	// Seq numbers a WebSocket heartbeat frame; the ack echoes it. Zero over HTTP.
	Seq                 uint64 `json:"seq,omitempty"`
	SupportsBatchImport bool   `json:"supports_batch_import,omitempty"`
	// InFlightTasks is the number of tasks the whole daemon is running or
	// admitting, not just this runtime's (CHE-2673). Nil from a daemon that does
	// not report it; zero is a real "idle".
	InFlightTasks *int `json:"in_flight_tasks,omitempty"`
	// LiveTaskIDs is the ids of every task the daemon still holds: claimed and
	// not yet finished, cancel-ack and process cleanup included (CHE-3114 part
	// 2). A cancelled run absent from it is proven stopped. Nil from a daemon
	// that does not report it, which proves nothing; an empty non-nil set is a
	// real "holds none".
	LiveTaskIDs *[]string `json:"live_task_ids,omitempty"`
	// DaemonUptimeMs is how long this daemon process has been up, sent with
	// LiveTaskIDs. A restarted daemon starts with an empty set while the runner
	// of a run it did not start can still be alive, so the server attests only
	// runs dispatched since the process booted. Nil attests nothing.
	DaemonUptimeMs *int64 `json:"daemon_uptime_ms,omitempty"`
	// HostTaskIDs is the MULTICA_TASK_ID of every live same-uid process on the
	// host (Linux /proc/*/environ), the proof that a runner outside this
	// daemon's live set is gone. Meaningful only when HostScanOK is true.
	HostTaskIDs *[]string `json:"host_task_ids,omitempty"`
	// HostScanOK is true only when the host scan read every process it must.
	// Nil or false (error, non-Linux host) leaves the uptime rule in force.
	HostScanOK *bool `json:"host_scan_ok,omitempty"`
	// HostSample is the daemon's latest host CPU/RAM/disk sample (per daemon,
	// not per runtime), repeated on every runtime heartbeat until the next
	// sample. Nil from a daemon that does not sample (older, macOS, Windows).
	HostSample *DaemonHostSample `json:"host_sample,omitempty"`
	// DiskPressure is true while the daemon's disk-pressure breaker holds new
	// issue claims because a watched filesystem is critically low on space or
	// inodes. Chat claims, heartbeats and GC continue. Absent when healthy.
	DiskPressure bool `json:"disk_pressure,omitempty"`
	// Hygiene is the daemon's host-hygiene readout (effective sandbox, GC and
	// disk-threshold settings with their source, breaker state, trash failures,
	// retained roots), so drift between hosts is one JSON diff. Nil from an
	// older daemon.
	Hygiene *DaemonHygiene `json:"hygiene,omitempty"`
	// SupportsQueuedUpdate: the daemon can hold a deferrable update while
	// busy and install it once idle (see DaemonHeartbeatPendingUpdate).
	SupportsQueuedUpdate bool `json:"supports_queued_update,omitempty"`
}

// HostSampleInterval is how often a daemon takes a host sample.
const HostSampleInterval = time.Minute

// HostSampleStaleAfter is three sample intervals: a sample older than this is
// unknown, never the last value.
const HostSampleStaleAfter = 3 * HostSampleInterval

// MaxHostSampleDisks bounds the mounts in one sample.
const MaxHostSampleDisks = 8

// DaemonHostSample is one host reading. SampledAt is truncated to the minute.
// DaemonHygieneSetting is one effective hygiene value and its source
// ("env", "config" or "default").
type DaemonHygieneSetting struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

// DaemonHygiene mirrors the `hygiene` block of `multica daemon status`.
type DaemonHygiene struct {
	SandboxMode        DaemonHygieneSetting `json:"sandbox_mode"`
	GCMaxBytes         DaemonHygieneSetting `json:"gc_max_bytes"`
	GCCompletedTaskTTL DaemonHygieneSetting `json:"gc_completed_task_ttl"`
	DiskMinFreePct     DaemonHygieneSetting `json:"disk_min_free_pct"`
	Breaker            string               `json:"breaker"`
	LimitingMount      string               `json:"limiting_mount"`
	TrashFailed        int                  `json:"trash_failed"`
	HomeCacheBytes     int64                `json:"home_cache_bytes"`
	RetainedRoots      int                  `json:"retained_roots"`
	ScannedAt          string               `json:"scanned_at,omitempty"`
}

type DaemonHostSample struct {
	SampledAt  time.Time        `json:"sampled_at"`
	CPUPercent float64          `json:"cpu_percent"`
	RAMPercent float64          `json:"ram_percent"`
	Disks      []DaemonHostDisk `json:"disks,omitempty"`
}

type DaemonHostDisk struct {
	MountPath string  `json:"mount_path"`
	Percent   float64 `json:"percent"`
}

// HostSampleStale reports whether a sample taken at sampledAt is stale at now.
func HostSampleStale(sampledAt, now time.Time) bool {
	return now.Sub(sampledAt) > HostSampleStaleAfter
}

// DaemonHeartbeatAckPayload is the server's reply to DaemonHeartbeatRequestPayload.
// JSON shape mirrors the HTTP heartbeat response so daemon code can decode either.
// ServerCapabilities is explicit server-to-daemon protocol negotiation. A
// daemon must not infer support from its own advertised client capabilities.
//
// RuntimeGone is the WebSocket replacement for the HTTP 404 "runtime not found"
// response. When the server discovers the runtime row was deleted (UI delete,
// 7-day offline GC), it sends back an ack with Status=HeartbeatStatusRuntimeGone
// and RuntimeGone=true rather than tearing down the connection with an error.
// The daemon reads this signal, prunes the stale runtime from its local state
// and re-registers; without it the dead UUID would keep heartbeating until the
// daemon process restarts.
type DaemonHeartbeatAckPayload struct {
	RuntimeID               string                                  `json:"runtime_id"`
	Status                  string                                  `json:"status"`
	ServerCapabilities      []string                                `json:"server_capabilities,omitempty"`
	RuntimeGone             bool                                    `json:"runtime_gone,omitempty"`
	PendingUpdate           *DaemonHeartbeatPendingUpdate           `json:"pending_update,omitempty"`
	PendingModelList        *DaemonHeartbeatPendingModelList        `json:"pending_model_list,omitempty"`
	PendingLocalSkills      *DaemonHeartbeatPendingLocalSkills      `json:"pending_local_skills,omitempty"`
	PendingLocalSkillImport *DaemonHeartbeatPendingLocalSkillImport `json:"pending_local_skill_import,omitempty"`
	// PendingLocalSkillImports carries multiple import requests in a single
	// heartbeat so the daemon can process them concurrently. Old daemons
	// that don't know this field silently ignore it (standard JSON behavior)
	// and fall back to the singular PendingLocalSkillImport above.
	PendingLocalSkillImports []DaemonHeartbeatPendingLocalSkillImport `json:"pending_local_skill_imports,omitempty"`
	// Paused is the machine's live pause (CHE-2673). Absent when the machine
	// takes work. The server claim gate holds either way; the daemon mirrors it.
	Paused *DaemonHeartbeatPaused `json:"paused,omitempty"`
	// Seq echoes DaemonHeartbeatRequestPayload.Seq of the heartbeat this ack
	// answers (WebSocket). Zero from a server that does not echo it.
	Seq uint64 `json:"seq,omitempty"`
}

// DaemonHeartbeatPaused is the desired pause state a heartbeat ack carries.
type DaemonHeartbeatPaused struct {
	Reason    string `json:"reason"`
	PausedAt  string `json:"paused_at"`
	ExpiresAt string `json:"expires_at"`
	// ExpiresInMs ends the pause that many ms after the heartbeat that carried
	// it was sent, on the daemon's monotonic clock, so host clock skew cannot
	// stretch it. Nil from a server that does not send it.
	ExpiresInMs *int64 `json:"expires_in_ms,omitempty"`
}

// HeartbeatStatusRuntimeGone is the ack Status used when the runtime row no
// longer exists server-side. Companion to DaemonHeartbeatAckPayload.RuntimeGone.
const HeartbeatStatusRuntimeGone = "runtime_gone"

// DaemonHeartbeatPendingUpdate describes a CLI-update action the daemon
// should run for the runtime.
type DaemonHeartbeatPendingUpdate struct {
	ID            string `json:"id"`
	TargetVersion string `json:"target_version"`
	// StartWithinMs and FinishWithinMs are measured from the send time of the
	// heartbeat whose ack carried them, on the daemon's monotonic clock. Nil
	// from a server that does not send them (and from a manual update).
	StartWithinMs  *int64 `json:"start_within_ms,omitempty"`
	FinishWithinMs *int64 `json:"finish_within_ms,omitempty"`
	// Deferrable: a busy daemon should hold this update, report "scheduled",
	// and install it once idle — only after the server accepts its "running"
	// report, which it refuses once the update was cancelled or expired. The
	// offer repeats on every heartbeat until then. Without it, the update
	// is running from delivery and a busy daemon fails it.
	Deferrable bool `json:"deferrable,omitempty"`
}

// DaemonHeartbeatPendingModelList describes a request for the daemon to
// enumerate the runtime's supported models.
type DaemonHeartbeatPendingModelList struct {
	ID string `json:"id"`
}

// DaemonHeartbeatPendingLocalSkills describes a request for the runtime's
// local-skill inventory.
type DaemonHeartbeatPendingLocalSkills struct {
	ID string `json:"id"`
}

// DaemonHeartbeatPendingLocalSkillImport describes a request to import a
// specific runtime local skill.
type DaemonHeartbeatPendingLocalSkillImport struct {
	ID       string `json:"id"`
	SkillKey string `json:"skill_key"`
}
