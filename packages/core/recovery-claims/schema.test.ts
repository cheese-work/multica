import { describe, expect, it } from "vitest";
import { RecoveryClaimPageSchema, RecoveryClaimReconcileSchema } from "./schema";

const claim = {
  id: "c1", state: "ambiguous", mode: "fresh_replay", issue_id: "i1", failed_task_id: "t1",
  successor_task_id: null, claimed_at: "2026-12-10T10:00:00Z", age_seconds: 3700, stale: true, live: false, paced: true,
};

describe("RecoveryClaimPageSchema", () => {
  it("reads the claims and the cursor of the next page", () => {
    expect(RecoveryClaimPageSchema.parse({ claims: [claim], next_cursor: "abc" })).toEqual({ claims: [claim], next_cursor: "abc" });
  });
  it("reads the last page as having no cursor", () => {
    expect(RecoveryClaimPageSchema.parse({ claims: [claim], next_cursor: null }).next_cursor).toBeNull();
    expect(RecoveryClaimPageSchema.parse({ claims: [claim] }).next_cursor).toBeNull();
  });
  it("treats a null list as empty and keeps unknown states", () => {
    expect(RecoveryClaimPageSchema.parse({ claims: null }).claims).toEqual([]);
    expect(RecoveryClaimPageSchema.parse({ claims: [{ ...claim, state: "future" }] }).claims[0]?.state).toBe("future");
  });
  it("defaults the optional fields an older server omits", () => {
    const [c] = RecoveryClaimPageSchema.parse({ claims: [{ id: "c", state: "claimed", failed_task_id: "t", claimed_at: "x" }] }).claims;
    expect(c).toMatchObject({ issue_id: null, successor_task_id: null, age_seconds: 0, stale: false, live: false, paced: true });
  });
  it("rejects a claim without an id", () => {
    expect(RecoveryClaimPageSchema.safeParse({ claims: [{ state: "claimed" }] }).success).toBe(false);
  });
});

describe("RecoveryClaimReconcileSchema", () => {
  it("reads the reconciled count", () => {
    expect(RecoveryClaimReconcileSchema.parse({ reconciled: 3 }).reconciled).toBe(3);
  });
  it("reads whether another batch may remain, defaulting to no", () => {
    expect(RecoveryClaimReconcileSchema.parse({ reconciled: 200, more: true }).more).toBe(true);
    expect(RecoveryClaimReconcileSchema.parse({ reconciled: 1 }).more).toBe(false);
  });
});
