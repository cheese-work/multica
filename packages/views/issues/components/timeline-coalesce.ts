/**
 * Timeline activity actions that coalesce differently from the default (the
 * same actor and action within 2 minutes fold into one row with a count).
 * Kept in this small module so the Go contract test can read them without the
 * large issue detail file joining the backend CI scope (CHE-6603 K9).
 */
export const NO_TIME_LIMIT_ACTIONS = new Set(["task_completed", "task_failed", "wakeup_checkin"]);

// Actions that name a distinct target or audit trail item must not overwrite
// each other: duplicate marks name a different issue on every row, and the
// upstream human property, relation and run-intervention activities
// (MUL-10886, v0.15.0) each carry their own from/to details.
export const NEVER_COALESCE_ACTIONS = new Set([
  "squad_leader_evaluated",
  "squad_handoff",
  "wakeup_created",
  "wakeup_enabled",
  "wakeup_disabled",
  "wakeup_deleted",
  "wakeup_triggered",
  "wakeup_timed_out",
  "wakeup_paused",
  "duplicate_marked",
  "duplicate_unmarked",
  "duplicate_added",
  "duplicate_removed",
  "project_changed",
  "parent_changed",
  "stage_changed",
  "blocker_added",
  "blocker_removed",
  "pr_linked",
  "pr_unlinked",
  "property_changed",
  "task_cancelled",
  "task_rerun",
  "task_reassigned",
]);
