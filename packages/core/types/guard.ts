/** Outcomes the guard writes to a run's decision log (`guard.Kind*`). */
export type GuardDecisionAction = "fixed" | "refused" | "plugin-error" | "shadow-hit" | "pass";

export interface GuardDayCounts {
  /** Calendar day in the viewer's time zone, `YYYY-MM-DD`. */
  day: string;
  fixed: number;
  refused: number;
  errors: number;
}

export interface GuardPluginStats {
  plugin: string;
  fixed: number;
  refused: number;
  errors: number;
  shadow_hits: number;
  passes: number;
  /** One row per day of the window, oldest first. */
  daily: GuardDayCounts[];
}

export interface GuardStats {
  days: number;
  tz: string;
  /** First day of the window, `YYYY-MM-DD`. */
  since: string;
  plugins: GuardPluginStats[];
}

export interface GuardDecision {
  id: string;
  task_id: string;
  /** RFC 3339. */
  time: string;
  plugin: string;
  /** Kept as sent: a newer server may add an outcome this client does not know. */
  action: string;
  tool: string;
  subcommand: string;
  /** The line the guard showed the agent. */
  line: string;
  issue: string;
  note: string;
  runtime: string;
}

export interface GuardDecisionFilters {
  plugin?: string;
  action?: string;
  since?: string;
  limit?: number;
}

/** One active one-time protected-path exception: one exact commit on one branch may change the named paths until `expires_at`. */
export interface ProtectedPathException {
  id: string;
  issue_id: string;
  name: string;
  repo_id: string;
  branch: string;
  head_sha: string;
  paths: string[];
  reason: string;
  expires_at: string;
  revoked_at: string | null;
  active: boolean;
}

/** One protected-path policy. Only the policy named `default` affects pushes. */
export interface ProtectedPathPolicy {
  name: string;
  patterns: string[];
  /** `workspace` is a stored row; `initial` is the built-in policy a name has until it is written. */
  source: "workspace" | "initial";
  updated_at: string | null;
  /** Digest of this version; a write names it as its base so a stale page cannot overwrite a newer policy. */
  sha256: string;
}
