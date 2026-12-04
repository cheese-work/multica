// @vitest-environment node
import { describe, expect, it } from "vitest";
import { createCorrectionGuard } from "./scroll-guard";

function setup() {
  let t = 1000;
  const guard = createCorrectionGuard(() => t);
  return { guard, tick: (ms: number) => (t += ms) };
}

describe("createCorrectionGuard", () => {
  it("lets a one-way settle through, however many corrections", () => {
    const { guard, tick } = setup();
    for (let i = 0; i < 10; i++) {
      expect(guard.allow(12)).toBe(true);
      tick(16);
    }
  });

  it("stops an alternating-sign pendulum after one flip", () => {
    const { guard, tick } = setup();
    const writes: boolean[] = [];
    for (let i = 0; i < 12; i++) {
      writes.push(guard.allow(i % 2 ? -40 : 40));
      tick(16);
    }
    expect(writes.filter(Boolean).length).toBeLessThanOrEqual(2);
    expect(writes.slice(-6).every((w) => !w)).toBe(true);
  });

  it("resumes once the scroller has been quiet", () => {
    const { guard, tick } = setup();
    for (let i = 0; i < 6; i++) {
      guard.allow(i % 2 ? -40 : 40);
      tick(16);
    }
    expect(guard.allow(40)).toBe(false);
    tick(1000);
    expect(guard.allow(40)).toBe(true);
  });

  it("treats a lone opposite correction after a pause as a fresh settle", () => {
    const { guard, tick } = setup();
    expect(guard.allow(40)).toBe(true);
    tick(500);
    expect(guard.allow(-40)).toBe(true);
    tick(500);
    expect(guard.allow(40)).toBe(true);
  });
});
