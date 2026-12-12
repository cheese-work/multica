// @vitest-environment node
import { describe, expect, it } from "vitest";
import { ANCHOR_CORRECTION_DEPTH_KEY, anchorCorrectionDepth, markAnchorCorrection } from "./anchor-correction";

describe("markAnchorCorrection", () => {
  it("counts the write as an anchor correction only while it runs", () => {
    let seen = -1;
    markAnchorCorrection(() => {
      seen = anchorCorrectionDepth();
    });
    expect(seen).toBe(1);
    expect(anchorCorrectionDepth()).toBe(0);
  });

  it("resets the depth when the write throws", () => {
    expect(() =>
      markAnchorCorrection(() => {
        throw new Error("write failed");
      }),
    ).toThrow("write failed");
    expect(anchorCorrectionDepth()).toBe(0);
  });

  it("shares its depth with the harness through a global symbol", () => {
    const g = globalThis as Record<symbol, number | undefined>;
    markAnchorCorrection(() => {
      expect(g[ANCHOR_CORRECTION_DEPTH_KEY]).toBe(1);
    });
  });
});
