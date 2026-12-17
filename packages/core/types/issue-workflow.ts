/**
 * Workspace workflows (MUL-7420).
 *
 * A workflow is a whole pipeline: an ordered pick from the shared status
 * catalog plus who each column hands an issue to. Every workflow lists todo,
 * done and cancelled; backlog and blocked are optional, and the five keep fixed
 * places at the ends. Entering a column through a status change assigns the
 * issue to the column's handler and, for an agent, starts its run with the
 * column's instructions. A project only picks a workflow; projects that name
 * none use the workspace's Default workflow.
 */

import type { IssueStatusIcon } from "./issue-status";

export type IssueWorkflowHandlerType =
  | "none"
  | "agent"
  | "squad"
  | "member"
  | "project_lead"
  | "creator"
  | "human_by_role"
  | "human_in_charge"
  | "author"
  | "reviewer"
  | "same_as";

export interface IssueWorkflowHandler {
  type: IssueWorkflowHandlerType;
  /** Set for agent, squad and member handlers; for same_as, the fallback agent. */
  id?: string;
  /** Set only for same_as: the status whose last handler the step takes. */
  step?: string;
}

/** A column with its handoff; handler "none" keeps the assignee. */
export interface IssueWorkflowStep {
  status_key: string;
  handler: IssueWorkflowHandler;
  instructions: string;
  /** Suggested status once the step is done; named in the handler's brief. */
  next_status_key?: string;
  /** Status to send the issue back to when it needs changes. */
  back_status_key?: string;
  /** Move an issue on this step to its next status when a linked PR's checks pass. */
  advance_on_ci_green?: boolean;
  /**
   * Entering the step leaves an assignee chosen on purpose in place. TEMPORARY:
   * CHE-5024 (per-issue workflows) replaces it. Set through the API/CLI; the
   * editor only preserves it.
   */
  keep_other_assignee?: boolean;
  /** Guarded exits; the first whose guard holds is taken. */
  edges?: IssueWorkflowEdge[];
  /** Conditions a status write must meet to put an issue into this step (CHE-2531). */
  entry?: IssueWorkflowEntryGate[];
  /** Entering the step starts a child issue on another workflow; a `children_done` edge joins. */
  sub_workflow?: IssueWorkflowSubWorkflow;
  /**
   * The handler picks where the issue goes next from the instructions, which
   * may reference statuses as `{{status:<key>}}`; no next or back status is
   * set and nothing defaults to the next column. Agent and squad steps only.
   */
  route_by_instructions?: boolean;
}

export interface IssueWorkflowSubWorkflow {
  workflow_id: string;
  stage?: number;
}

export type IssueWorkflowEntryMode = "off" | "warn" | "block";

/** One entry condition of a step, e.g. `{ guard: "pr.ready", mode: "block", member_override: true }`. */
export interface IssueWorkflowEntryGate {
  guard: string;
  mode: IssueWorkflowEntryMode;
  /** Whether a person may pass a failed block gate with a reason. Default true. */
  member_override?: boolean;
  /** Guard parameter, e.g. an estimate limit. Kept so a save does not drop it. */
  param?: string;
  /** Scopes `upstream_checked` to these project ids (CHE-5583). */
  projects?: string[];
}

/** One exit of a step, e.g. `{ to: "done", guard: "pr.merged", timeout: "72h" }`. */
export interface IssueWorkflowEdge {
  to: string;
  guard: string;
  timeout?: string;
  on_timeout?: string;
}

export interface IssueWorkflow {
  id: string;
  workspace_id: string;
  name: string;
  description: string;
  /** The workspace Default: used by every project that names no workflow. */
  is_default: boolean;
  /** The member who owns the workflow and may edit it; null for Default. */
  owner_id: string | null;
  steps: IssueWorkflowStep[];
  /**
   * Most runs one issue may start before the workflow blocks it. Null when the
   * workflow keeps the platform default (15).
   */
  max_runs_per_issue?: number | null;
  /** Whether a child issue's PRs count for the parent's PR edges. Default true. */
  include_child_prs?: boolean;
  /** Projects currently using this workflow. */
  project_ids: string[];
  created_at: string;
  updated_at: string;
  /** Full-precision updated_at; empty from a server that predates it. */
  version?: string;
  /** Why the last save went through lint errors; null when it was clean. */
  lint_override_reason?: string | null;
  lint_overridden_at?: string | null;
  /** Findings of the last save (warnings, info, waived errors); stored and returned on every read. */
  lint_findings?: IssueWorkflowLintFinding[];
}

export interface IssueWorkflowLintFinding {
  rule: string;
  level: "error" | "warning" | "info";
  step?: string;
  message: string;
  hint?: string;
  waived?: boolean;
  waive_reason?: string;
}

export interface ListIssueWorkflowsResponse {
  workflows: IssueWorkflow[];
  total: number;
}

/** A status for a new column, created with the workflow write. */
export interface NewWorkflowStatus {
  name: string;
  category?: string;
  color?: string;
  /** Presentation-only; empty/absent keeps the category default. */
  icon?: IssueStatusIcon | "";
}

/** A column of a workflow write: an existing status or a new one, with its handoff. */
export type IssueWorkflowStepInput = ({ status_key: string } | { new_status: NewWorkflowStatus }) &
  Partial<SetWorkflowHandoffRequest>;

export interface IssueWorkflowWriteRequest {
  name?: string;
  description?: string;
  /**
   * Every column with its handoff. The server adds todo, done and cancelled
   * when missing and places the fixed columns; backlog and blocked are listed
   * only when included.
   */
  steps?: IssueWorkflowStepInput[];
  /** 1 to 1000 sets the run budget, 0 restores the default; omit to keep it. */
  max_runs_per_issue?: number;
  include_child_prs?: boolean;
  /** A save with unwaived lint errors is refused (422) unless it carries a reason here. */
  lint_override?: string;
  /** Destination for issues on statuses an edit removes, keyed by removed status. */
  status_mapping?: Record<string, string>;
  dry_run?: boolean;
  /**
   * The `version` of the workflow the edit started from. The server refuses the
   * save with 409 `workflow_changed_elsewhere` when the workflow has moved on.
   */
  expected_version?: string;
}

/** A status some issues are on that the target workflow does not list. */
export interface IssueWorkflowMappingRequirement {
  status_key: string;
  issue_count: number;
  suggested_status_key: string;
}

/** A status some issues are on that both workflows list, so they keep it. */
export interface IssueWorkflowStatusCount {
  status_key: string;
  issue_count: number;
}

export interface IssueWorkflowMappingPlan {
  required: IssueWorkflowMappingRequirement[];
  unchanged: IssueWorkflowStatusCount[];
  total_issues: number;
  affected_issues: number;
}

export interface SetProjectWorkflowRequest {
  /** null switches the project back to the Default workflow. */
  workflow_id: string | null;
  status_mapping?: Record<string, string>;
  dry_run?: boolean;
}

export interface IssueWorkflowDryRunResponse {
  dry_run: true;
  plan: IssueWorkflowMappingPlan;
}

/** An active run of the agent a handoff takes the issue from. */
export interface WorkflowHandoffRun {
  task_id: string;
  agent_id: string;
  status: string;
  started_at: string | null;
}

/**
 * What moving an issue to a status would do under its project's workflow
 * (MUL-7420). `handoff` is false for the Default workflow and for steps that
 * keep the assignee.
 */
export interface WorkflowHandoffPreview {
  handoff: boolean;
  workflow_name: string;
  from_status: string;
  to_status: string;
  handler_type: "agent" | "squad" | "member" | null;
  handler_id: string | null;
  previous_assignee_type: string | null;
  previous_assignee_id: string | null;
  previous_runs: WorkflowHandoffRun[];
  /** The brief the handler's run receives; empty for a member handler. */
  brief: string;
  /** The move assigns the handler without starting a run (a coded block that
   *  routes to a decision or a cancel). */
  run_suppressed?: boolean;
}

/** A workflow's handoff for one column; handler "none" clears it. */
export interface SetWorkflowHandoffRequest {
  handler: IssueWorkflowHandler;
  instructions?: string;
  next_status_key?: string;
  back_status_key?: string;
  advance_on_ci_green?: boolean;
  /** TEMPORARY, CHE-5024: see IssueWorkflowStep. */
  keep_other_assignee?: boolean;
  edges?: IssueWorkflowEdge[];
  route_by_instructions?: boolean;
}
