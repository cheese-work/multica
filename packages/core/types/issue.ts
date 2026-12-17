import type { Label } from "./label";
import type { IssuePropertyValues } from "./property";

/** Four lifecycle classifications. User-facing columns group by status key. */
export type IssueStatusCategory =
  | "unstarted"
  | "started"
  | "done"
  | "closed";

/** The seven built-in status keys kept for issue/API compatibility. */
export type BuiltInIssueStatus =
  | "backlog"
  | "todo"
  | "in_progress"
  | "in_review"
  | "done"
  | "blocked"
  | "cancelled";

/**
 * A status KEY as stored on the issue: one of the 7 built-ins, or a custom key
 * an admin defined for this workspace.
 *
 * OPEN by design. `(string & {})` keeps editor autocomplete for the 7 built-ins
 * while accepting any catalog key, which is what the server has always been
 * able to send. Anything that needs presentation (label, colour, board column)
 * must resolve the key to its CATEGORY first — `useIssueStatuses(wsId)` in a
 * component, `statusCategoryOfKey` in a pure path. (MUL-6243)
 */
export type IssueStatus = BuiltInIssueStatus | (string & {});

export type IssuePriority = "urgent" | "high" | "medium" | "low" | "none";

export type IssueAssigneeType = "member" | "agent" | "squad";

export interface IssueReaction {
  id: string;
  issue_id: string;
  actor_type: string;
  actor_id: string;
  emoji: string;
  created_at: string;
  issue_revision?: number;
}

/**
 * Per-issue metadata is a flat KV map agents use to record pipeline state
 * (PR number, pipeline_status, waiting_on, ...). Values are primitives only —
 * string / number / bool — enforced by both the API and the DB. Always
 * present in responses (empty object when unset) so reads don't need a
 * nil guard on the parent field.
 */
/** Why a move to `blocked` happens (CHE-13181); mirrors the server enum. */
export type BlockedReasonCode =
  | "human"
  | "dependency"
  | "host"
  | "access"
  | "review_gate"
  | "obsolete"
  | "other";

/** The reason fields of a move to `blocked`: sent with the write and with its handoff preview. */
export interface BlockedReasonSelection {
  reason_code?: BlockedReasonCode;
  blocked_on?: string;
}

export type IssueMetadataValue = string | number | boolean;
export type IssueMetadata = Record<string, IssueMetadataValue>;

export interface SourceContextAttachment {
  id: string;
  source_attachment_id?: string;
  owner_type: "issue" | "comment" | (string & {});
  owner_id: string;
  filename: string;
  content_type: string;
  size_bytes: number;
  created_at: string;
}

export interface SourceContextAuthor {
  type: "member" | "agent" | (string & {});
  id: string;
  name: string;
}

export interface SourceContextIssueSnapshot {
  id: string;
  identifier: string;
  number: number;
  title: string;
  description: string | null;
  created_at: string;
  updated_at: string;
  revision: number;
  attachments: SourceContextAttachment[];
}

export interface SourceContextCommentSnapshot {
  id: string;
  parent_id: string | null;
  type: string;
  content: string;
  author: SourceContextAuthor;
  created_at: string;
  updated_at: string;
  revision: number;
  attachments: SourceContextAttachment[];
  /** A comment deleted while it had replies: kept, empty, so they keep their parent. */
  deleted?: boolean;
}

export interface SourceContextSnapshot {
  /** Capture metadata is present on a persisted detail snapshot and omitted
   * from the pre-submit preview payload. */
  version?: number;
  captured_by_user_id?: string;
  captured_at?: string;
  source_issue: SourceContextIssueSnapshot;
  comment_thread: SourceContextCommentSnapshot[];
  anchor_comment_id: string;
}

export interface SourceContextLimitUsage {
  comment_count: number;
  text_bytes: number;
  attachment_count: number;
  attachment_bytes: number;
}

export interface SourceContextPreview extends SourceContextSnapshot {
  capture_token: string;
  limits: SourceContextLimitUsage;
}

export interface SourceContextAuthorState {
  type: string;
  id: string;
  captured_name: string;
  current_name?: string;
  state: string;
}

export interface SourceContextDescriptionAttachmentChange {
  kind: "added" | "removed" | "replaced" | (string & {});
  attachment_id: string;
  filename: string;
  previous_filename?: string;
}

export interface SourceContextChangeDetails {
  changed_comment_ids: string[];
  added_comments?: SourceContextCommentSnapshot[];
  removed_comment_ids?: string[];
  description_attachment_changes: SourceContextDescriptionAttachmentChange[];
}

export interface IssueSourceContext {
  id: string;
  version: number;
  usage: "read_only_historical_background" | (string & {});
  captured_at: string;
  display_state: "unchanged" | "changed" | "deleted" | "unavailable" | (string & {});
  source_issue_state: "unchanged" | "changed" | "deleted" | "unavailable" | (string & {});
  comment_thread_state: "unchanged" | "changed" | "unavailable" | (string & {});
  anchor_comment_state: "available" | "deleted" | "unavailable" | (string & {});
  can_open_current_source: boolean;
  change_reasons?: string[];
  change_details?: SourceContextChangeDetails;
  current_source?: { issue_id: string; identifier: string; anchor_comment_id: string };
  source_author_state?: SourceContextAuthorState[];
  snapshot: SourceContextSnapshot;
}

/**
 * An issue with an agent result the viewer has not seen yet
 * (`GET /api/issues/unread`). `outcome` is `completed` | `failed` for a run, or
 * `manual` when the viewer marked it unread; `agent_id` and `task_id` are null
 * for manual. `comment_id` is the last comment that run left on the issue, null
 * when it left none.
 */
export interface IssueUnread {
  issue_id: string;
  outcome: string;
  agent_id: string | null;
  task_id: string | null;
  comment_id: string | null;
  created_at: string;
}

/** The original a duplicate points at: enough to link it and show its status. */
export interface IssueDuplicateOf {
  id: string;
  identifier: string;
  title: string;
  status: IssueStatus;
}

export interface IssueBlocker extends IssueDuplicateOf {
 via: "manual" | "stage" | string;
 closed: boolean;
}

export type AutopilotTriggerSource = "schedule" | "manual" | "webhook" | "api" | (string & {});

/** Lightweight detail-only origin metadata for issues created by an autopilot. */
export interface IssueAutopilotOrigin {
  autopilot_id?: string;
  autopilot_title?: string;
  trigger_source?: AutopilotTriggerSource;
  triggered_at?: string;
  webhook_event?: string;
}

/**
 * The hold a full per-owner WIP cap put on an unstarted issue's queued run.
 * `limit` and `in_flight` are the cap's numbers when the hold was stamped; the
 * owner's live count is `Agent.wip`.
 */
export interface IssueWipHold {
  reason: string;
  scope: "owner" | "project" | (string & {});
  since: string;
  limit?: number;
  in_flight?: number;
  task_id: string;
  owner_id: string | null;
}

/** An issue the stale-WIP sweep moved back to backlog and nobody has touched since. */
export interface IssueWipParked {
  parked_at: string;
  /** The status it was parked from; a resume goes back there. */
  from: string;
  idle_since: string | null;
  ttl_hours: number | null;
  owner_id: string | null;
  activity_id: string;
}

/**
 * WIP state of an issue. Absent on a rendering that did not load it (realtime
 * payloads, grouped and table rows): absent means "not loaded", never "not
 * started". Loaded by the issue detail, the issue lists and the update response.
 */
export interface IssueWip {
  /** Null while the issue holds no slot. */
  started_at: string | null;
  owner_id: string | null;
  hold: IssueWipHold | null;
  parked: IssueWipParked | null;
}

export interface Issue {
 blocked_by?: IssueBlocker[];
 blocked_count?: number;
 /** The issues waiting on this one. Only the detail read carries it. */
 blocking?: IssueBlocker[];
  id: string;
  workspace_id: string;
  number: number;
  identifier: string;
  title: string;
  description: string | null;
  status: IssueStatus;
  /**
   * The category `status` belongs to, when the endpoint resolved it. Optional
   * because older backends did not emit it. Built-in keys map to a category
   * locally; use `issueStatusCategory(issue)` rather than reading this directly.
   */
  status_category?: IssueStatusCategory;
  /**
   * A CUSTOM status's display name, carried beside the key. Empty for the 7
   * built-ins, which are localized from the key — prefer `useStatusLabel`,
   * which handles both and stays correct when an admin renames a status.
   *
   * Optional only for compatibility with a server that predates it; a current
   * server always sends the field. (MUL-6749)
   */
  status_name?: string;
  /** True while the run budget, not a person, holds this issue in blocked. Absent when false. (CHE-5285) */
  run_budget_blocked?: boolean;
  priority: IssuePriority;
  assignee_type: IssueAssigneeType | null;
  assignee_id: string | null;
  creator_type: IssueAssigneeType;
  creator_id: string;
  /**
   * The member this issue was created for: set when an agent creates it on
   * their behalf. The "human by role" workflow handler hands to them first.
   */
  requested_by_id?: string | null;
  /** How the issue was made; server-set. Empty for older issues and web/desktop forms. */
  created_via?: string | null;
  requester_id?: string | null;
  parent_issue_id: string | null;
  /**
   * The original this issue duplicates (MUL-7349): present only while the
   * issue is cancelled and the original still exists, resolved by the server.
   * Absent when connected to an older backend.
   */
  duplicate_of?: IssueDuplicateOf | null;
  project_id: string | null;
  /** The workflow this issue follows instead of its project's; null follows the project. */
  workflow_id?: string | null;
  position: number;
  // Ordered barrier group among sibling sub-issues (null = unstaged). The
  // parent assignee is woken when a stage closes while a later one waits;
  // see server/internal/service/issue_wakeup_system.go.
  stage: number | null;
  // Calendar days as date-only "YYYY-MM-DD" (no time, no timezone). Use the
  // helpers in @multica/core/issues/date to format/compare — never `new Date()`
  // + local formatting, which shifts the day by the viewer's offset.
  start_date: string | null;
  due_date: string | null;
  /** Earliest inherited due date (own, parent or prerequisite); absent when none or closed. */
  effective_due?: string;
  /** `own`, `parent:<key>` or `prereq_of:<key>`; present with `effective_due`. */
  due_source?: string;
  diagnostics?: { type: string; members?: string[] }[];
  metadata: IssueMetadata;
  // Custom property values keyed by property definition id. Always present
  // in responses (empty object when unset), mirroring `metadata`.
  properties: IssuePropertyValues;
  reactions?: IssueReaction[];
  labels?: Label[];
  created_at: string;
  updated_at: string;
  /** Monotonic server revision; absent when connected to an older backend. */
  revision?: number;
  /** Moves only when the description changes; absent on older backends. */
  description_revision?: number;
  /**
   * Null until the server's historical activity backfill reaches this row.
   * This RFC3339 timestamp may include sub-second precision while legacy
   * created_at/updated_at values are second-precision; parse before comparing.
   */
  last_activity_at?: string | null;
  /** WIP stamp, hold and parked marker (CHE-13096). See `IssueWip`. */
  wip?: IssueWip;
  /** Present only on issue detail responses for issues created from a comment. */
  source_context?: IssueSourceContext;
  /** Present only on issue detail responses for issues created by an autopilot. */
  autopilot_origin?: IssueAutopilotOrigin;
}

/** Where a comment lives and enough text to recognise it — backs comment-ID chips. */
export interface CommentPreview {
  comment_id: string;
  issue_id: string;
  issue_identifier: string;
  author_type: string;
  author_id: string;
  author_name: string;
  preview: string;
}
