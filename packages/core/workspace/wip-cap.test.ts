// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  WIP_CAP_LIMIT_MAX,
  isValidWipCapLimit,
  readWipCapLimit,
  withWipCapLimit,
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

describe("withWipCapLimit", () => {
  it("sets the limit and keeps the other wip_cap keys and other settings", () => {
    const next = withWipCapLimit(
      { other: 1, wip_cap: { limit: 8, exclude_coordinators: false, urgent_bypass: true } },
      3,
    );
    expect(next).toEqual({
      other: 1,
      wip_cap: { limit: 3, exclude_coordinators: false, urgent_bypass: true },
    });
  });

  it("creates wip_cap when absent", () => {
    expect(withWipCapLimit({}, 0)).toEqual({ wip_cap: { limit: 0 } });
  });
});
