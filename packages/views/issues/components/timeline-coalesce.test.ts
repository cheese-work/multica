import { describe, expect, it } from "vitest";
import { NEVER_COALESCE_ACTIONS, NO_TIME_LIMIT_ACTIONS } from "./timeline-coalesce";

// Upstream v0.15.0 inline NEVER_COALESCE_ACTIONS list in issue-detail.tsx.
// `squad_handoff` arrived in v0.14.x (MUL-9986) and the rest with the human
// property, relation and run-intervention activities (MUL-10886, 0a5a46549f).
// The fork keeps the list in timeline-coalesce.ts, so an upstream sync that
// adds an action there must add it here too (CHE-12509).
const UPSTREAM_NEVER_COALESCE_ACTIONS = [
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
] as const;

// The upstream human activities (MUL-10886) that each name their own target.
const UPSTREAM_HUMAN_ACTIVITY_ACTIONS = [
  "wakeup_enabled",
  "wakeup_disabled",
  "wakeup_deleted",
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
] as const;

describe("timeline coalesce lists", () => {
  it.each(UPSTREAM_HUMAN_ACTIVITY_ACTIONS)("never coalesces the upstream human activity %s", (action) => {
    expect(NEVER_COALESCE_ACTIONS.has(action)).toBe(true);
  });

  it("holds every upstream never-coalesce action", () => {
    const missing = UPSTREAM_NEVER_COALESCE_ACTIONS.filter((action) => !NEVER_COALESCE_ACTIONS.has(action));
    expect(missing).toEqual([]);
  });

  it("keeps the never-coalesce and no-time-limit lists disjoint", () => {
    const both = [...NO_TIME_LIMIT_ACTIONS].filter((action) => NEVER_COALESCE_ACTIONS.has(action));
    expect(both).toEqual([]);
  });

  // Mirrors wakeupCoalescesOnPurpose in timeline_activity_contract_test.go.
  it.each(["wakeup_skipped", "wakeup_rearmed"])("still folds repeated %s rows", (action) => {
    expect(NEVER_COALESCE_ACTIONS.has(action)).toBe(false);
  });
});
