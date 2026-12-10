import { describe, expect, it } from "vitest";
import { RecoveryClaimListSchema, RecoveryClaimReconcileSchema } from "./schema";

const claim = {
  id: "c1", state: "ambiguous", mode: "fresh_replay", issue_id: "i1", failed_task_id: "t1",
  successor_task_id: null, claimed_at: "2026-12-10T10:00:00Z", age_seconds: 3700, stale: true, live: false,
};

describe("RecoveryClaimListSchema", () => {
  it("unwraps the server list", () => {
    expect(RecoveryClaimListSchema.parse({ claims: [claim] })).toEqual([claim]);
  });
  it("treats a null list as empty and keeps unknown states", () => {
    expect(RecoveryClaimListSchema.parse({ claims: null })).toEqual([]);
    expect(RecoveryClaimListSchema.parse({ claims: [{ ...claim, state: "future" }] })[0]?.state).toBe("future");
  });
  it("defaults the optional fields an older server omits", () => {
    const [c] = RecoveryClaimListSchema.parse({ claims: [{ id: "c", state: "claimed", failed_task_id: "t", claimed_at: "x" }] });
    expect(c).toMatchObject({ issue_id: null, successor_task_id: null, age_seconds: 0, stale: false, live: false });
  });
  it("rejects a claim without an id", () => {
    expect(RecoveryClaimListSchema.safeParse({ claims: [{ state: "claimed" }] }).success).toBe(false);
  });
});

describe("RecoveryClaimReconcileSchema", () => {
  it("reads the reconciled count", () => {
    expect(RecoveryClaimReconcileSchema.parse({ reconciled: 3 }).reconciled).toBe(3);
  });
});
