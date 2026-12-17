package daemon

import (
	"encoding/json"

	"github.com/multica-ai/multica/server/internal/daemon/initctx"
	"github.com/multica-ai/multica/server/internal/runtimeapps"
	"github.com/multica-ai/multica/server/pkg/credentialexec"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

// AgentEntry describes a single available agent CLI.
type AgentEntry struct {
	Path string // stable startup-resolved CLI entry point; launch resolution may follow platform links to a concrete path
	// Command is the bare command name or MULTICA_*_PATH value that Path was
	// resolved from at startup. It is kept so the daemon can re-resolve Path
	// if the pinned executable later vanishes — e.g. a version manager
	// (Homebrew Cask, nvm/fnm) does an in-place upgrade that deletes the old
	// versioned directory Path points into. Empty for synthesized entries
	// (custom runtime profiles) that carry an absolute path directly. See
	// Daemon.resolveAgentEntry and MUL-4486.
	Command string
	Model   string // model override (optional)
}

// Runtime represents a registered daemon runtime.
type Runtime struct {
	ID          string          `json:"id"`
	WorkspaceID string          `json:"workspace_id,omitempty"`
	Name        string          `json:"name"`
	Provider    string          `json:"provider"`
	Status      string          `json:"status"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	// ProfileID is non-empty when this runtime was registered from a
	// workspace custom runtime profile (MUL-3284). It links the runtime row
	// back to the profile so the daemon can resolve the profile's
	// command_name to the executable to launch. Built-in (provider-detected)
	// runtimes leave this empty.
	ProfileID string `json:"profile_id,omitempty"`
}

// RepoData holds repository information from the workspace.
type RepoData struct {
	URL         string   `json:"url"`
	Description string   `json:"description,omitempty"`
	Ref         string   `json:"ref,omitempty"`
	SparsePaths []string `json:"sparse_paths,omitempty"`
}

// ProjectResourceData mirrors handler.ProjectResourceData — a single project
// resource as delivered to the daemon. resource_ref is type-specific JSON.
type ProjectResourceData struct {
	ID           string          `json:"id"`
	ResourceType string          `json:"resource_type"`
	ResourceRef  json.RawMessage `json:"resource_ref"`
	Label        string          `json:"label,omitempty"`
}

// ConnectedAppData keeps the claim-response field local to daemon types while
// sharing the canonical JSON shape with the runtime app metadata package.
type ConnectedAppData = runtimeapps.ConnectedApp

// IssueStatusData mirrors one active custom workspace status from the claim
// payload (MUL-6460). Mirror field: internal/handler/agent.go
// TaskIssueStatusData, same JSON names.
type IssueStatusData struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Category    string `json:"category"`
	Description string `json:"description,omitempty"`
}

// ProjectWorkflowData mirrors the claim payload's project workflow (MUL-7420).
// Brief is rendered by the server for this run — the assignee's or an
// observer's — and goes into the per-turn prompt as is.
type ProjectWorkflowData struct {
	Brief string `json:"brief"`
	// StatusMap marks a status-map brief (MUL-9913); an older server sends
	// the per-step command brief and leaves it false.
	StatusMap bool `json:"status_map,omitempty"`
}

// Task represents a claimed task from the server.
// Agent data (name, skills) is populated by the claim endpoint.
type Task struct {
	RequireCredentialIsolation bool                    `json:"require_credential_isolation,omitempty"`
	CredentialExecutionBinding *credentialexec.Binding `json:"credential_execution_binding,omitempty"`
	// StartClaimSupported gates retries when talking to older servers.
	StartClaimSupported bool `json:"start_claim_supported,omitempty"`
	// AppliedSettingsSupported: the server accepts this claim's applied-settings report.
	AppliedSettingsSupported bool                   `json:"applied_settings_supported,omitempty"`
	DispatchedAt             string                 `json:"dispatched_at,omitempty"`
	ID                       string                 `json:"id"`
	AgentID                  string                 `json:"agent_id"`
	RuntimeID                string                 `json:"runtime_id"`
	IssueID                  string                 `json:"issue_id"`
	WorkspaceID              string                 `json:"workspace_id"`
	WorkspaceSlug            string                 `json:"workspace_slug,omitempty"`
	IssueIdentifier          string                 `json:"issue_identifier,omitempty"`
	RootIssueIdentifier      string                 `json:"root_issue_identifier,omitempty"` // identifier of the root of this issue's parent chain (CHE-6498 S6a); empty on old servers
	RemoteMCPConnections     []remotemcp.Connection `json:"remote_mcp_connections,omitempty"`
	// Profile, Scopes, Epoch and TaintIDs are the server's claim-time launch hint
	// (CHE-2216 plan 3.1). Read the profile through EffectiveProfile.
	Profile  string   `json:"profile,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
	Epoch    int64    `json:"epoch,omitempty"`
	TaintIDs []string `json:"taint_ids,omitempty"`
	// PinnedBaseSHA and PinnedHeadSHA seed an elevated run's synthetic base
	// (CHE-2216 plan 3.5): the head pin when set, otherwise the base pin.
	PinnedBaseSHA string `json:"pinned_base_sha,omitempty"`
	PinnedHeadSHA string `json:"pinned_head_sha,omitempty"`
	// IntakeRun, PinnedBranch and PinnedRepo are the claim-time intake pin (CHE-2216 plan 3.6).
	IntakeRun    bool   `json:"intake_run,omitempty"`
	PinnedBranch string `json:"pinned_branch,omitempty"`
	PinnedRepo   string `json:"pinned_repo,omitempty"`
	// ContinuePR marks PinnedBranch/PinnedRepo as the issue's open PR that this
	// run continues (CHE-12232), not an intake pin.
	ContinuePR bool `json:"continue_pr,omitempty"`
	// RemoteMCPDaemonToken stays inside the daemon and authenticates the local
	// broker's credential-resolution calls. It must never enter agent env/config.
	RemoteMCPDaemonToken string `json:"remote_mcp_daemon_token,omitempty"`
	// DoopTaskAssertion is the server-signed, short-lived task identity doop
	// verifies (CHE-7064 D1.6). Absent when the server has no signing key.
	DoopTaskAssertion string `json:"doop_task_assertion,omitempty"`
	// PluginHookTools are this workspace's agent-trigger plugin hooks, which
	// the local MCP server presents to the agent as tools. Resolved by the
	// server at claim time; the daemon never reads plugin state itself.
	PluginHookTools []PluginHookTool `json:"plugin_hook_tools,omitempty"`
	// WorkspaceContext mirrors workspace.context (the per-workspace system
	// prompt set in Settings → General). Server populates this on every claim
	// regardless of task kind so the daemon can inject `## Workspace Context`
	// into the brief. Empty when the owner hasn't set one.
	WorkspaceContext string `json:"workspace_context,omitempty"`
	// IssueStatuses mirrors the claim payload's active CUSTOM status catalog
	// (MUL-6460): key/name/category/description per status, already in catalog
	// order. Rendered into the brief's status-command line; empty (including on
	// old servers that never send the field) keeps the brief byte-identical to
	// the built-in-only form. IssueStatusesOmitted is the cap overflow count.
	IssueStatuses                 []IssueStatusData      `json:"issue_statuses,omitempty"`
	IssueStatusesOmitted          int                    `json:"issue_statuses_omitted,omitempty"`
	ProjectWorkflow               *ProjectWorkflowData   `json:"project_workflow,omitempty"`
	ThreadName                    string                 `json:"thread_name,omitempty"` // semantic title for provider-native session/thread history
	Agent                         *AgentData             `json:"agent,omitempty"`
	ModelOverride                 string                 `json:"model_override,omitempty"` // claim-time snapshot of the agent's persistent OpenClaw model override
	ConnectedApps                 []ConnectedAppData     `json:"connected_apps,omitempty"` // per-run app capabilities mounted through runtime MCP overlays
	AppsGatewayToken              string                 `json:"apps_gateway_token,omitempty"` // task-scoped run token minted for daemon-managed CLI app auth sidecars
	Repos                         []RepoData             `json:"repos,omitempty"`
	ProjectID                     string                 `json:"project_id,omitempty"`                       // active project for this task, when present
	ProjectTitle                  string                 `json:"project_title,omitempty"`                    // human-readable project title for context injection
	ProjectDescription            string                 `json:"project_description,omitempty"`              // durable project-level context injected into the brief
	ProjectArchived               bool                   `json:"project_archived,omitempty"`                 // project is archived; the brief says so
	ProjectResources              []ProjectResourceData  `json:"project_resources,omitempty"`                // project-scoped resources to expose to the agent
	IsLeaderTask                  bool                   `json:"is_leader_task,omitempty"`                   // true when executing in the squad-leader coordinator role
	LeaderRoleResolved            bool                   `json:"leader_role_resolved,omitempty"`             // server capability: IsLeaderTask/SquadID authoritatively answer "is this a leader run". Absent on servers predating it — those before #4951 never sent is_leader_task at all, later ones send it without this guarantee — so taskIsSquadLeader falls back to the briefing marker for both (MUL-5811)
	DocsEnabled                   bool                   `json:"docs_enabled,omitempty"`                     // whether the server serves Docs; current servers always send true. Absent on servers predating it, or false where an older server's docs_v1 flag was off: the brief leaves out the `multica doc` and mention://doc lines
	PriorSessionID                string                 `json:"prior_session_id,omitempty"`                 // Claude session ID from a previous task on this issue
	PriorWorkDir                  string                 `json:"prior_work_dir,omitempty"`                   // work_dir from a previous task on this issue
	PriorSessionResumeUnavailable bool                   `json:"prior_session_resume_unavailable,omitempty"` // MUL-5305: server signals a more recent Codex session was withheld (rollout missing) and PriorSessionID (if any) is an older fallback; the run must disclose the continuity gap even if that older session resumes cleanly. Absent/false on old servers.
	TriggerCommentID              string                 `json:"trigger_comment_id,omitempty"`               // comment that triggered this task
	TriggerKind                   string                 `json:"trigger_kind,omitempty"`                     // CHE-5485: "status_handoff" marks trigger_comment_id as handoff context for an assignment-style run, not a comment to answer
	CoalescedCommentIDs           []string               `json:"coalesced_comment_ids,omitempty"`            // MUL-4195: earlier comments folded into this run while it was still queued; the agent must address these in addition to the (newest) triggering comment. Empty for old servers / non-merged runs
	CoalescedComments             []CoalescedCommentData `json:"coalesced_comments,omitempty"`               // MUL-4195: full detail of the folded comments (thread_id/author/created_at/content) so the prompt can address each without assuming a shared thread. Empty for old servers / non-merged runs
	TriggerThreadID               string                 `json:"trigger_thread_id,omitempty"`                // root comment ID for the triggering thread; falls back to trigger_comment_id on old servers
	TriggerReplyOverride          bool                   `json:"trigger_reply_override,omitempty"`           // when true, route replies to TriggerReplyParentID (or top-level when empty) instead of nesting under TriggerCommentID
	TriggerReplyParentID          string                 `json:"trigger_reply_parent_id,omitempty"`          // explicit --parent target when TriggerReplyOverride is true; empty means top-level comment
	TriggerCommentContent         string                 `json:"trigger_comment_content,omitempty"`          // content of the triggering comment
	TriggerThreadContext          string                 `json:"trigger_thread_context,omitempty"`           // CHE-2070: bounded plain-text transcript (root + last replies) of the triggering thread, excluding the trigger itself; empty on old servers
	TriggerAuthorType             string                 `json:"trigger_author_type,omitempty"`              // "agent" or "member" — author kind for the triggering comment
	TriggerAuthorName             string                 `json:"trigger_author_name,omitempty"`              // display name of the triggering comment author
	TriggerRepeatCount            int                    `json:"trigger_repeat_count,omitempty"`             // CHE-9042: earlier identical comments by the same member; omitted for a first-time message or an old server
	TriggerRepeatIDs              []string               `json:"trigger_repeat_ids,omitempty"`               // CHE-9042: those earlier comment ids, oldest first
	TriggerCommentEditedAt        string                 `json:"trigger_comment_edited_at,omitempty"`        // MUL-8218: set when the trigger comment was edited after the resumed session's run started, so the resumed history may quote an earlier version. Empty on old servers / unedited comments
	TriggerCommentRevision        int64                  `json:"trigger_comment_revision,omitempty"`         // MUL-8218: current revision of the trigger comment; sent alongside TriggerCommentEditedAt
	NewCommentCount               int                    `json:"new_comment_count,omitempty"`                // issue-wide comments since this agent's last run (excludes its own and the injected trigger); 0/omitted for old daemons or cold start
	NewCommentsSince              string                 `json:"new_comments_since,omitempty"`               // RFC3339 anchor (last run's started_at) the count is measured from; empty on cold start
	NewCommentsDeltaKnown         bool                   `json:"new_comments_delta_known,omitempty"`         // the server actually computed the issue-wide delta this claim (both reads succeeded). A zero NewCommentCount means "nothing was said" only when this is true; otherwise the zero is a failed read, a cold start, or an old server, and the prompt must not present it as the comment scan's answer (MUL-6984)
	IssueStateDeltaKnown          bool                   `json:"issue_state_delta_known,omitempty"`          // MUL-7344: the server compared the issue's title/description against the snapshot taken at this agent's previous run on this issue. Same contract as NewCommentsDeltaKnown — absent means NOT compared (cold start, no prior snapshot, read error, old server), and the prompt must then keep telling the agent to read the issue
	IssueChangedFields            []string               `json:"issue_changed_fields,omitempty"`             // subset of title,description in that order; empty alongside IssueStateDeltaKnown means unchanged. Fields outside that set (status, assignee, priority, labels, parent, due, stage, project, metadata) are not compared and must never be reported as checked; status and assignee ship their current values instead
	IssueStatus                   string                 `json:"issue_status,omitempty"`                     // the issue's status key at claim time; sent whether or not the delta is known
	IssueAssigneeType             string                 `json:"issue_assignee_type,omitempty"`              // "agent", "member" or "squad" at claim time; empty when unassigned
	IssueAssigneeID               string                 `json:"issue_assignee_id,omitempty"`                // assignee UUID at claim time; empty when unassigned
	ChatSessionID                 string                 `json:"chat_session_id,omitempty"`                  // non-empty for chat tasks
	ChatChannelType               string                 `json:"chat_channel_type,omitempty"`                // "slack" when the chat session is backed by an IM channel; empty for a web-only chat. Drives the channel-awareness block in the prompt
	ChatOpenAskIDs                []string               `json:"chat_open_ask_ids,omitempty"`                // this agent's open DM asks for the human, oldest first; the ids `multica chat reply-state` may name (CHE-4150)
	ChatChannelDeliversFiles      bool                   `json:"chat_channel_delivers_files,omitempty"`      // server capability: this deployment carries a file the agent produces the last hop into this conversation. Absent on a server predating it, which reads as false — the run is told to describe its file in words, and the worst case is a delivery that could have happened did not. Must never be re-derived from chat_channel_type: whether the hop exists depends on the SERVER's storage and adapter wiring, which no daemon can see (MUL-4899)
	ChatType                      string                 `json:"chat_type,omitempty"`                        // "group" when the channel conversation is a shared room, "p2p" for a 1:1 with the bot. Empty for a web chat or an old server; the per-turn prompt then reports unknown rather than guessing 1:1
	ChatInThread                  bool                   `json:"chat_in_thread,omitempty"`                   // true when the latest @mention was a thread reply; selects which read command the prompt tells the agent to start with
	ChatMessage                   string                 `json:"chat_message,omitempty"`                     // user message content for chat tasks
	ChatDecisionContext           string                 `json:"chat_decision_context,omitempty"`            // open decision request(s) this DM reply may answer; the server wrote their ping, so no resumed session holds it
	ChatSkillMessage              *string                `json:"chat_skill_message,omitempty"`               // verified member-authored input only; excludes system kickoff and agent messages
	ChatResumeMessage             *string                `json:"chat_resume_message,omitempty"`              // input excluding guidance already in PriorSessionID
	ChatMessageAttachments        []ChatAttachmentMeta   `json:"chat_message_attachments,omitempty"`         // attachments linked to the chat message; agent uses these to `multica attachment download <id>`
	ChatIntro                     bool                   `json:"chat_intro,omitempty"`                       // legacy compatibility for historical is_agent_intro sessions; new agent creation no longer creates these chats
	RegenerateQuickActionsFor     string                 `json:"regenerate_quick_actions_for,omitempty"`     // set only by servers predating server-side quick-actions generation (MUL-5573). Read as a REFUSAL marker, never executed: see the guard in runTask
	AutopilotRunID                string                 `json:"autopilot_run_id,omitempty"`                 // non-empty for autopilot run_only tasks
	AutopilotID                   string                 `json:"autopilot_id,omitempty"`                     // autopilot that spawned this run
	AutopilotTitle                string                 `json:"autopilot_title,omitempty"`                  // autopilot title used as task context
	AutopilotDescription          string                 `json:"autopilot_description,omitempty"`            // autopilot description used as task prompt
	AutopilotSource               string                 `json:"autopilot_source,omitempty"`                 // manual, schedule, webhook, or api
	Script                        *TaskScript            `json:"script,omitempty"`                           // non-nil for script-mode autopilot tasks: run the allowlisted script with no model session
	AutopilotTriggerPayload       json.RawMessage        `json:"autopilot_trigger_payload,omitempty"`        // optional trigger payload for webhook/api runs
	DocID                         string                 `json:"doc_id,omitempty"`                           // non-empty for doc discussion tasks (MUL-9933)
	DocThreadID                   string                 `json:"doc_thread_id,omitempty"`                    // the discussion's first comment; replies go under it
	DocCommentID                  string                 `json:"doc_comment_id,omitempty"`                   // the comment that triggered the run
	DocTitle                      string                 `json:"doc_title,omitempty"`                        // the doc's title
	DocThreadQuote                string                 `json:"doc_thread_quote,omitempty"`                 // the doc text the discussion is about
	DocCommentContent             string                 `json:"doc_comment_content,omitempty"`              // the triggering comment; empty when it was deleted before the claim
	DocCommentAuthorName          string                 `json:"doc_comment_author_name,omitempty"`          // who wrote the triggering comment
	QuickCreatePrompt             string                 `json:"quick_create_prompt,omitempty"`              // user's natural-language input for quick-create tasks
	QuickCreatePriority           string                 `json:"quick_create_priority,omitempty"`            // explicit priority selected in quick-create
	QuickCreateDueDate            string                 `json:"quick_create_due_date,omitempty"`            // explicit calendar due date selected in quick-create
	QuickCreateFill               bool                   `json:"quick_create_fill,omitempty"`                // CHE-6090: workspace setting quick_create_fill is on; the agent fills every field the modal left empty
	QuickCreateTitleTypes         []string               `json:"quick_create_title_types,omitempty"`         // CHE-6090: type keys of the workspace workflow_by_type map
	QuickCreateDiscovery          bool                   `json:"quick_create_discovery,omitempty"`           // CHE-9075: workspace setting quick_create_discovery is on and the effective workflow has a Discovery step; an unclear request is filed in `investigating`
	QuickCreateAttachmentIDs      []string               `json:"quick_create_attachment_ids,omitempty"`      // attachments uploaded in the quick-create prompt and bound by issue create
	QuickCreateSourceContext      json.RawMessage        `json:"quick_create_source_context,omitempty"`      // immutable historical context, separate from the new instruction
	BackgroundJob                 string                 `json:"background_job,omitempty"`                   // non-empty for an output_only background task (CHE-4100): the job name, e.g. dm_title
	BackgroundInput               string                 `json:"background_input,omitempty"`                 // the bounded input the server stored in the task context; the whole prompt for a background task
	BackgroundRunSeconds          int                    `json:"background_run_secs,omitempty"`              // run deadline from the job spec; 0 keeps the daemon default
	HandoffNote                   string                 `json:"handoff_note,omitempty"`                     // legacy assignment handoff instruction; rendered only in the per-turn prompt
	// CheckpointBlock is a pre-rendered checkpoint-briefing block (CHE-489):
	// the server computes and diffs the prior checkpoint against the live
	// comment scan, then sends the finished Markdown so the daemon only has
	// to append it, the same pattern WorkspaceContext uses. Empty when no
	// usable checkpoint exists yet (cold start) or the server predates the
	// feature. Rendered by daemon.perTurnContextBlocks, never the cached
	// prefix, so a changing checkpoint costs only this turn's tokens
	// (MUL-5377).
	CheckpointBlock  string `json:"checkpoint_block,omitempty"`
	WakeupID         string `json:"wakeup_id,omitempty"`
	WakeupSystemRule string `json:"wakeup_system_rule,omitempty"` // a platform rule (e.g. child_done) started the run
	WakeupJoined     string `json:"wakeup_joined,omitempty"`      // wakeups that joined this run instead of queuing their own

	ChatSource *protocol.ChatSource `json:"chat_source,omitempty"`
	// ChatFeishuSource is the Feishu ids of the message a Feishu chat task
	// answers. Older servers omit it and the prompt then lists no ids.
	ChatFeishuSource *protocol.FeishuSource `json:"chat_feishu_source,omitempty"`

	SquadID               string `json:"squad_id,omitempty"`                // when the picker was a squad, the squad's UUID; Agent is still the resolved leader
	SquadName             string `json:"squad_name,omitempty"`              // display name for the picker squad, used in prompt text
	ParentIssueID         string `json:"parent_issue_id,omitempty"`         // for quick-create tasks opened from "Add sub issue" — UUID of the parent issue the new issue should be filed under
	ParentIssueIdentifier string `json:"parent_issue_identifier,omitempty"` // human-readable identifier (e.g. MUL-123) of the quick-create parent issue, used in prompt context
	// ParentIssue is the parent of the issue this run works on, for runs on a
	// sub-issue; unrelated to the quick-create ParentIssueID above. Absent on
	// old servers and for issues without a parent, and then no parent block is
	// rendered.
	ParentIssue *ParentIssueData `json:"parent_issue,omitempty"`
	// RequestingUserName + RequestingUserProfileDescription describe the human
	// the agent is working on behalf of. v1 sources them from the runtime
	// owner (the user who registered the daemon). Empty when the runtime has
	// no owner (cloud / system runtimes) or the user hasn't set a description.
	// Injected into the brief under `## Requesting User`; omitted entirely
	// when description is empty so the agent doesn't see a useless heading.
	RequestingUserName               string `json:"requesting_user_name,omitempty"`
	RequestingUserProfileDescription string `json:"requesting_user_profile_description,omitempty"`
	// Initiator* are the existing claim fields for the human whose authority
	// this run uses (originator_user_id). The direct comment trigger author is
	// carried separately in trigger_author_*. Empty when no originator exists.
	// The daemon renders ## On Behalf Of per turn; its effective credentials
	// remain scoped to the runtime owner. See MUL-2645, GH-8674.
	InitiatorType  string `json:"initiator_type,omitempty"`
	InitiatorID    string `json:"initiator_id,omitempty"`
	InitiatorName  string `json:"initiator_name,omitempty"`
	InitiatorEmail string `json:"initiator_email,omitempty"`
	// CancelAckProof is echoed in the cancel-ack to prove this daemon ran the task.
	CancelAckProof string `json:"cancel_ack_proof,omitempty"`
	// Agent Git identity fields (MUL-10855). Omitted by older servers.
	RuntimeOwnerID       string `json:"runtime_owner_id,omitempty"`
	AccountableUserID    string `json:"accountable_user_id,omitempty"`
	InitiatorGitHubLogin string `json:"initiator_github_login,omitempty"`
	InitiatorGitName     string `json:"initiator_git_name,omitempty"`
	InitiatorGitEmail    string `json:"initiator_git_email,omitempty"`
	AgentGitIdentityMode string `json:"agent_git_identity_mode,omitempty"`
	GitHubBotName        string `json:"github_bot_name,omitempty"`
	GitHubBotEmail       string `json:"github_bot_email,omitempty"`
	// AuthToken is the task-scoped credential the server mints at claim time.
	// The daemon injects it into the spawned agent as MULTICA_TOKEN so the
	// agent never sees the daemon's own (often workspace-owner) credential.
	// Empty or non-task-scoped values are fatal for writable agent tasks; the
	// daemon must not fall back to its own token. See MUL-3292.
	AuthToken string `json:"auth_token,omitempty"`
}

// ChatAttachmentMeta is the structured attachment metadata the daemon
// hands to the agent for chat tasks. We pass id + filename + content_type
// so the chat prompt can list them explicitly and instruct the agent to
// run `multica attachment download <id>` instead of guessing from a
// signed CDN URL (which expires).
type ChatAttachmentMeta struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
}

// TaskSupplementAttachment is one attachment on a steered comment or chat
// message. The mirror struct on the server side lives in
// internal/handler/task_supplement.go with the same JSON field names.
type TaskSupplementAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
}

// CoalescedCommentData mirrors the server-side struct (handler.CoalescedCommentData):
// the full detail of a comment folded into this run while it was still queued
// (MUL-4195). The prompt embeds each one directly so the agent addresses every
// folded comment without assuming they all live in the triggering thread.
type CoalescedCommentData struct {
	ID                  string `json:"id"`
	ThreadID            string `json:"thread_id,omitempty"`
	AuthorType          string `json:"author_type,omitempty"`
	AuthorName          string `json:"author_name,omitempty"`
	Content             string `json:"content"`
	CreatedAt           string `json:"created_at,omitempty"`
	EditedAt            string `json:"edited_at,omitempty"` // MUL-8218: set when this comment was edited after the resumed session's run started; empty on old servers / unedited comments
	Revision            int64  `json:"revision,omitempty"`  // MUL-8218: current revision, sent alongside EditedAt
	ReplyParentOverride bool   `json:"reply_parent_override,omitempty"`
	ReplyParentID       string `json:"reply_parent_id,omitempty"`
}

// ParentIssueData mirrors handler.ClaimParentIssue. Identifier is empty when
// the server could not resolve the workspace prefix.
type ParentIssueData struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier,omitempty"`
	Title      string `json:"title"`
	Status     string `json:"status"`
}

// AgentData holds agent details returned by the claim endpoint.
type AgentData struct {
	ID                    string                     `json:"id"`
	Name                  string                     `json:"name"`
	Instructions          string                     `json:"instructions"`
	Skills                []SkillData                `json:"skills,omitempty"`
	SkillRefs             []SkillRefData             `json:"skill_refs,omitempty"`
	CustomEnv             map[string]string          `json:"custom_env,omitempty"`
	CustomArgs            []string                   `json:"custom_args,omitempty"`
	McpConfig             json.RawMessage            `json:"mcp_config,omitempty"`
	Model                 string                     `json:"model,omitempty"`
	ThinkingLevel         string                     `json:"thinking_level,omitempty"`
	ServiceTier           string                     `json:"service_tier,omitempty"`
	DisabledRuntimeSkills []DisabledRuntimeSkillData `json:"disabled_runtime_skills,omitempty"`
	// RuntimeConfig is the per-provider runtime_config JSON as stored on
	// the agent record, forwarded verbatim by the claim endpoint. The
	// daemon decodes provider-specific fields (e.g. openclaw mode +
	// gateway endpoint, see issue #3260); other backends ignore it.
	RuntimeConfig json.RawMessage `json:"runtime_config,omitempty"`
	// HarnessProfile is the server-resolved profile (agent override >
	// workspace default > personal). Empty means personal (CHE-3706).
	HarnessProfile string `json:"harness_profile,omitempty"`
}

// DisabledRuntimeSkillData is the task-wire identity of one runtime-local
// skill that must be hidden from this agent's provider process.
type DisabledRuntimeSkillData struct {
	RuntimeID string `json:"runtime_id"`
	Provider  string `json:"provider"`
	Root      string `json:"root"`
	Key       string `json:"key"`
	Name      string `json:"name,omitempty"`
	Plugin    string `json:"plugin,omitempty"`
}

// SkillData represents a structured skill for task execution.
type SkillData struct {
	ID          string          `json:"id"`
	Source      string          `json:"source,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Hash        string          `json:"hash,omitempty"`
	SizeBytes   int64           `json:"size_bytes,omitempty"`
	Content     string          `json:"content"`
	Files       []SkillFileData `json:"files,omitempty"`
}

// SkillFileData represents a supporting file within a skill.
type SkillFileData struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

type SkillRefData struct {
	ID          string             `json:"id"`
	Source      string             `json:"source"`
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	Hash        string             `json:"hash"`
	SizeBytes   int64              `json:"size_bytes"`
	FileCount   int                `json:"file_count"`
	Files       []SkillFileRefData `json:"files,omitempty"`
}

type SkillFileRefData struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// TaskUsageEntry represents token usage for a single model during a task execution.
type TaskUsageEntry struct {
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	// CacheWrite1hTokens is the part of CacheWriteTokens written with the
	// 1-hour TTL. Omitted (not 0) when the run carried no split, so the server
	// stores NULL and keeps pricing the write at the 5-minute rate.
	CacheWrite1hTokens *int64 `json:"cache_write_1h_tokens,omitempty"`
	// CostUSDTicks is the provider's own price for this usage, in 1e-10 USD.
	// Omitted when the agent reports no cost, which is the common case — the
	// server then leaves the column NULL and the client estimates from the
	// pricing table instead. See agent.TokenUsage.CostUSDTicks.
	CostUSDTicks int64 `json:"cost_usd_ticks,omitempty"`
	// ContextTier is an explicit request-level context tier ("standard" or
	// "over_200k") when the provider reports per-request prompt sizes.
	ContextTier string `json:"context_tier,omitempty"`
}

func cloneTaskUsageEntries(entries []TaskUsageEntry) []TaskUsageEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]TaskUsageEntry, len(entries))
	for i, e := range entries {
		if e.CacheWrite1hTokens != nil {
			v := *e.CacheWrite1hTokens
			e.CacheWrite1hTokens = &v
		}
		out[i] = e
	}
	return out
}

func (e TaskUsageEntry) equal(other TaskUsageEntry) bool {
	if e.Provider != other.Provider ||
		e.Model != other.Model ||
		e.InputTokens != other.InputTokens ||
		e.OutputTokens != other.OutputTokens ||
		e.CacheReadTokens != other.CacheReadTokens ||
		e.CacheWriteTokens != other.CacheWriteTokens ||
		e.CostUSDTicks != other.CostUSDTicks ||
		e.ContextTier != other.ContextTier {
		return false
	}
	if (e.CacheWrite1hTokens == nil) != (other.CacheWrite1hTokens == nil) {
		return false
	}
	return e.CacheWrite1hTokens == nil || *e.CacheWrite1hTokens == *other.CacheWrite1hTokens
}

// TaskScript is the script a script-mode autopilot task asks the daemon to run.
// Name is looked up in the daemon's own allowlist; the server never names an
// executable.
type TaskScript struct {
	Name string   `json:"name"`
	Args []string `json:"args"`
}

// TaskResult is the outcome of executing a task.
type TaskResult struct {
	Status     string `json:"status"`
	Comment    string `json:"comment"`
	BranchName string `json:"branch_name,omitempty"`
	EnvType    string `json:"env_type,omitempty"`
	SessionID  string `json:"session_id,omitempty"` // Claude session ID for future resumption
	WorkDir    string `json:"work_dir,omitempty"`   // working directory used during execution
	// DurableWorkDir replaces WorkDir only after a disposable local worktree
	// was finalized and its removal was confirmed. Empty keeps WorkDir authoritative.
	DurableWorkDir     string `json:"durable_work_dir,omitempty"`
	EnvRoot            string `json:"-"` // env root dir for writing GC metadata (not sent to server)
	FailureReason      string `json:"-"` // classifier forwarded to FailTask on the blocked path; empty falls back to 'agent_error'
	NoToolCallsStarted bool   `json:"-"` // positive evidence from the original prompt
	// SessionRolloutMissing is set when the daemon withheld this task's Codex
	// session because its rollout was not in the store (MUL-5305). Forwarded to
	// the terminal report so the server clears the resume pointer and flags the
	// continuity gap for the next claim. Not part of the wire result itself.
	SessionRolloutMissing bool `json:"-"`
	// TimeoutCheckpoint is the git state, last tool calls and near-limit
	// warning outcome of a run that hit its wall-clock cap. Forwarded on the
	// fail callback only; nil for every other outcome (CHE-9762).
	TimeoutCheckpoint *timeoutCheckpoint `json:"-"`
	// RetiredSessionID names a session this run was told to resume and then
	// abandoned as unresumable (GH #6066). Forwarded on every terminal path,
	// including the completed one: a fresh-session retry that SUCCEEDS is
	// precisely when the abandoned id would otherwise stay selectable.
	RetiredSessionID string           `json:"-"`
	Usage            []TaskUsageEntry `json:"usage,omitempty"` // per-model token usage
	undeliveredUsage []TaskUsageEntry `json:"-"`               // final usage retained for durable terminal replay when initial POST failed
	// ContextTokens / ContextWindow: prompt size of the run's last model call
	// and the model's context window, 0 when the backend cannot say. Forwarded
	// on the /complete callback only.
	ContextTokens int64 `json:"-"`
	ContextWindow int64 `json:"-"`
	// InitContext is the first-prompt token report. Forwarded on the /complete
	// callback only; nil when the brief or prompt was not built.
	InitContext *initctx.Report `json:"-"`
}

// PluginHookTool is one agent-trigger plugin hook, as the agent will see it.
//
// Mirrors service.PluginHookTool on the wire. Declared here rather than
// imported so the daemon does not depend on the server's service package —
// same reason Task itself is a daemon-side type.
type PluginHookTool struct {
	InstallationID string          `json:"installation_id"`
	HookKey        string          `json:"hook_key"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	InputSchema    json.RawMessage `json:"input_schema,omitempty"`
}

// EffectiveProfile is "elevated" only when the server said so; a missing or
// unknown value (older server) is "restricted".
func (t Task) EffectiveProfile() string {
	if t.Profile == "elevated" {
		return "elevated"
	}
	return "restricted"
}

// DisableProviderWebTools reports whether the run starts with the provider's
// server-side web tools off (CHE-2216 plan 3.3).
func (t Task) DisableProviderWebTools() bool {
	return t.EffectiveProfile() == "elevated"
}

// isStatusHandoff reports a run whose trigger comment is handoff context from a
// status move (CHE-5485), not a comment the run must answer.
func (t Task) isStatusHandoff() bool { return t.TriggerKind == "status_handoff" }
