// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  WIP_CAP_LIMIT_MAX,
  isValidWipCapLimit,
  isValidWipDecayHours,
  isValidWipMaxWait,
  readWipCapLimit,
  readWipCapSettings,
  readWipDecaySettings,
  wipCapOutrunsDecay,
  wipRolloutStep,
} from "./wip-cap";

describe("readWipCapLimit", () => {
  it("is off (0) when nothing usable is saved", () => {
    expect(readWipCapLimit(undefined)).toBe(0);
    expect(readWipCapLimit({})).toBe(0);
    expect(readWipCapLimit({ wip_cap: "3" })).toBe(0);
    expect(readWipCapLimit({ wip_cap: { limit: -1 } })).toBe(0);
    expect(readWipCapLimit({ wip_cap: { limit: 2.5 } })).toBe(0);
  });

  it("reads the saved per-owner limit", () => {
    expect(readWipCapLimit({ wip_cap: { limit: 3 } })).toBe(3);
  });
});

describe("isValidWipCapLimit", () => {
  it("accepts whole numbers from 0 (off) to the maximum", () => {
    expect([0, 1, 3, WIP_CAP_LIMIT_MAX, WIP_CAP_LIMIT_MAX + 1, -1, 1.5].map(isValidWipCapLimit)).toEqual([
      true, true, true, true, false, false, false,
    ]);
  });
});

describe("readWipCapSettings", () => {
  it("defaults to finish-first off and the 120 minute wait the server uses", () => {
    expect(readWipCapSettings(undefined)).toEqual({ limit: 0, finishFirst: false, maxWaitMinutes: 120 });
    expect(readWipCapSettings({ wip_cap: { finish_first: "true", max_wait_minutes: 0 } })).toEqual({
      limit: 0,
      finishFirst: false,
      maxWaitMinutes: 120,
    });
  });

  it("reads the saved values", () => {
    expect(readWipCapSettings({ wip_cap: { limit: 3, finish_first: true, max_wait_minutes: 45 } })).toEqual({
      limit: 3,
      finishFirst: true,
      maxWaitMinutes: 45,
    });
  });
});

describe("readWipDecaySettings", () => {
  it("is off with 24 h and 72 h when nothing usable is saved", () => {
    const off = { mode: "off", inProgressHours: 24, blockedHours: 72 };
    expect(readWipDecaySettings(undefined)).toEqual(off);
    expect(readWipDecaySettings({ wip_decay: { mode: "bogus", in_progress_hours: -2, blocked_hours: 9999 } })).toEqual(off);
  });

  it("reads mode and TTLs, fractions included", () => {
    expect(readWipDecaySettings({ wip_decay: { mode: "act", in_progress_hours: 0.5, blocked_hours: 48 } })).toEqual({
      mode: "act",
      inProgressHours: 0.5,
      blockedHours: 48,
    });
  });
});

describe("validators", () => {
  it("bounds the wait to 1..99999 whole minutes and the TTL to 0..720 hours", () => {
    expect([0, 1, 99999, 100000, 1.5].map(isValidWipMaxWait)).toEqual([false, true, true, false, false]);
    expect([0, 0.5, 720, 721, Number.NaN].map(isValidWipDecayHours)).toEqual([false, true, true, false, false]);
  });
});

describe("rollout", () => {
  it("walks off, decay shadow, decay act, then the cap", () => {
    expect(wipRolloutStep({})).toBe("off");
    expect(wipRolloutStep({ wip_decay: { mode: "shadow" } })).toBe("decay_shadow");
    expect(wipRolloutStep({ wip_decay: { mode: "act" } })).toBe("decay_act");
    expect(wipRolloutStep({ wip_decay: { mode: "act" }, wip_cap: { limit: 3 } })).toBe("cap");
  });

  it("warns when the cap is on and decay does not park stale work", () => {
    expect(wipCapOutrunsDecay({ wip_cap: { limit: 3 } })).toBe(true);
    expect(wipCapOutrunsDecay({ wip_cap: { limit: 3 }, wip_decay: { mode: "shadow" } })).toBe(true);
    expect(wipCapOutrunsDecay({ wip_cap: { limit: 3 }, wip_decay: { mode: "act" } })).toBe(false);
    expect(wipCapOutrunsDecay({ wip_decay: { mode: "off" } })).toBe(false);
  });
});
